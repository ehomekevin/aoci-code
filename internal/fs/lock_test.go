//go:build darwin || linux || windows

package fs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func mustAcquireLock(t *testing.T, anchor string) *Lock {
	t.Helper()
	lock, err := acquireLockWith(anchor, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	return lock
}

func receiveLockTest[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the lock test barrier")
		var zero T
		return zero
	}
}

func TestKernelLockSerializesPinnedWaiters(t *testing.T) {
	for _, count := range []int{2, 6} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			anchor := filepath.Join(t.TempDir(), "lock")
			incumbent := mustAcquireLock(t, anchor)
			initial := make(chan bool, count)
			resume := make(chan struct{})
			var resumeOnce sync.Once
			unblock := func() { resumeOnce.Do(func() { close(resume) }) }
			type result struct {
				lock *Lock
				err  error
			}
			done := make(chan result, count)
			var attempts sync.Map
			previous := tryKernelLock
			tryKernelLock = func(file *os.File) (bool, error) {
				busy, err := previous(file)
				first, _ := attempts.LoadOrStore(file, new(sync.Once))
				first.(*sync.Once).Do(func() {
					initial <- busy && err == nil
					<-resume
				})
				return busy, err
			}
			var workers sync.WaitGroup
			defer func() {
				unblock()
				_ = incumbent.Release()
				workers.Wait()
				for len(done) > 0 {
					if next := <-done; next.lock != nil {
						_ = next.lock.Release()
					}
				}
				tryKernelLock = previous
			}()
			for range count {
				workers.Go(func() {
					lock, err := acquireLockWith(anchor, 4*time.Second)
					done <- result{lock, err}
				})
			}
			for range count {
				if !receiveLockTest(t, initial) {
					t.Fatal("waiter acquired while incumbent held the native lock")
				}
			}
			if err := incumbent.Release(); err != nil {
				t.Fatal(err)
			}
			unblock()
			next := receiveLockTest(t, done)
			if next.err != nil {
				t.Fatal(next.err)
			}
			// Every waiter has already made a real failed syscall. While the
			// first winner holds its handle, this independent handle must be busy.
			defer next.lock.Release()
			file, err := openKernelLock(anchor+".mutex", false)
			if err != nil {
				t.Fatal(err)
			}
			busy, err := previous(file)
			_ = file.Close()
			if err != nil || !busy {
				t.Fatalf("winner returned without exclusive ownership: busy=%v err=%v", busy, err)
			}
			_ = next.lock.Release()
			for i := 1; i < count; i++ {
				next := receiveLockTest(t, done)
				if next.err != nil {
					t.Fatal(next.err)
				}
				_ = next.lock.Release()
			}
		})
	}
}

func TestKernelLockSurvivesNamesAndExpiresOnKill(t *testing.T) {
	const helper = "AOCI_TEST_KERNEL_LOCK_PATH"
	if path := os.Getenv(helper); path != "" {
		lock := mustAcquireLock(t, path)
		fmt.Println("locked")
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = lock.Release()
		return
	}
	anchor := filepath.Join(t.TempDir(), "lock")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKernelLockSurvivesNamesAndExpiresOnKill$")
	child.Env = append(os.Environ(), helper+"="+anchor)
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		_ = in.Close()
		if !waited {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	if got, err := bufio.NewReader(out).ReadString('\n'); err != nil || got != "locked\n" {
		t.Fatalf("child did not take the lock: %q %v", got, err)
	}
	before, err := os.Lstat(anchor)
	if err != nil {
		t.Fatal(err)
	}
	if lock, err := acquireLockWith(anchor, 0); !errors.Is(err, ErrLockTimeout) {
		if lock != nil {
			_ = lock.Release()
		}
		t.Fatalf("another process's lock was not exclusive: %v", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err = child.Wait()
	waited = true
	if err == nil {
		t.Fatal("holder was not killed")
	}
	next := mustAcquireLock(t, anchor)
	if err := next.Release(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{anchor, anchor + ".mutex"} {
		after, err := os.Lstat(name)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("lock name was replaced after kill or Release: %s %v", name, err)
		}
	}
}

func TestKernelLockIgnoresAgeAndRejectsPIDMetadata(t *testing.T) {
	anchor := filepath.Join(t.TempDir(), "lock")
	lock := mustAcquireLock(t, anchor)
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(anchor, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLockWith(anchor, 0); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("an old but held inode was reclaimed: %v", err)
	}
	_ = lock.Release()
	legacy := fmt.Sprintf(`{"pid":%d,"token":"prior-boot","process_identity":"different-start"}`, os.Getpid())
	if err := os.WriteFile(anchor, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLockWith(anchor, time.Second); !errors.Is(err, ErrLockUnsafe) {
		t.Fatalf("legacy metadata with a reused PID was taken over: %v", err)
	}
	if data, err := os.ReadFile(anchor); err != nil || string(data) != legacy {
		t.Fatalf("legacy lock bytes were modified: %q %v", data, err)
	}
}

func TestKernelLockRejectsExternalNameChanges(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		replace      bool
		want         error
	}{
		{"anchor-removed", "", false, ErrLockTimeout},
		{"anchor-replaced", "", true, ErrLockUnsafe},
		{"mutex-removed", ".mutex", false, ErrLockUnsafe},
		{"mutex-replaced", ".mutex", true, ErrLockUnsafe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			anchor := filepath.Join(t.TempDir(), "lock")
			lock := mustAcquireLock(t, anchor)
			path := anchor + tc.suffix
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if tc.replace {
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := acquireLockWith(anchor, 0); !errors.Is(err, tc.want) {
				t.Fatalf("second writer saw %v, want %v", err, tc.want)
			}
			if tc.name == "anchor-removed" {
				_ = lock.Release()
				next := mustAcquireLock(t, anchor)
				info, err := next.file.Stat()
				if err != nil {
					t.Fatal(err)
				}
				if err := matchLockFile(anchor, info); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestKernelLockChecksNamesAfterOpening(t *testing.T) {
	anchor := filepath.Join(t.TempDir(), "lock")
	previous := tryKernelLock
	t.Cleanup(func() { tryKernelLock = previous })
	tryKernelLock = func(file *os.File) (bool, error) {
		busy, err := previous(file)
		if err == nil && !busy {
			if err := os.Rename(anchor+".mutex", anchor+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(anchor+".mutex", nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return busy, err
	}
	if _, err := acquireLockWith(anchor, 0); !errors.Is(err, ErrLockUnsafe) {
		t.Fatalf("replaced mutex was accepted after flock: %v", err)
	}
	if _, err := os.Lstat(anchor); !os.IsNotExist(err) {
		t.Fatalf("linked an unlocked replacement inode: %v", err)
	}
}

func TestKernelLockUnsupportedDoesNotWait(t *testing.T) {
	anchor := filepath.Join(t.TempDir(), "lock")
	calls := 0
	previous := tryKernelLock
	t.Cleanup(func() { tryKernelLock = previous })
	tryKernelLock = func(*os.File) (bool, error) {
		calls++
		if calls > 1 {
			t.Fatal("polled the kernel after a permanent failure")
		}
		return false, ErrLockUnsupported
	}
	if _, err := acquireLockWith(anchor, time.Second); !errors.Is(err, ErrLockUnsupported) || calls != 1 {
		t.Fatalf("unsupported lock was not returned immediately: %v (calls %d)", err, calls)
	}
}
