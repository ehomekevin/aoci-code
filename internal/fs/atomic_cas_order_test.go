package fs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The intent is written before the swap (audit G1-01). A process stopped
// between the two leaves an intent over an untouched target and no swap, and
// the next CAS write clears it and proceeds; the reverse order left a swap
// with no intent, which recovery refuses forever.
func TestAtomicWriteCASStoppedBetweenIntentAndSwapRecovers(t *testing.T) {
	dir := t.TempDir()
	target := dir + "/asset.txt"
	if err := os.WriteFile(target, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := func(b []byte) string { d := sha256.Sum256(b); return hex.EncodeToString(d[:]) }
	stop := errors.New("stopped")
	previous := afterAtomicCASIntent
	t.Cleanup(func() { afterAtomicCASIntent = previous })
	afterAtomicCASIntent = func(string) {
		if _, err := os.Lstat(target + ".aoci-cas.intent"); err != nil {
			t.Errorf("the intent must exist before the swap is written: %v", err)
		}
		if _, err := os.Lstat(target + ".aoci-cas.swap"); !os.IsNotExist(err) {
			t.Errorf("no swap may exist before the intent: %v", err)
		}
		panic(stop)
	}
	func() {
		defer func() {
			if r := recover(); r != stop {
				panic(r)
			}
		}()
		_ = AtomicWriteCAS(target, []byte("v2\n"), sum([]byte("v1\n")))
	}()
	afterAtomicCASIntent = previous
	if data, _ := os.ReadFile(target); string(data) != "v1\n" {
		t.Fatalf("the target must be untouched: %q", data)
	}
	if err := AtomicWriteCAS(target, []byte("v3\n"), sum([]byte("v1\n"))); err != nil {
		t.Fatalf("the next write must recover the stopped one and proceed: %v", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "v3\n" {
		t.Fatalf("got %q", data)
	}
	for _, leftover := range []string{".aoci-cas.intent", ".aoci-cas.swap"} {
		if _, err := os.Lstat(target + leftover); !os.IsNotExist(err) {
			t.Fatalf("%s must be gone", leftover)
		}
	}
}

// A shared lock directory owned by someone else, or not a directory at all,
// moves this user's CAS locks to a directory of its own (audit G1-06).

func TestAllAtomicCASOperationsShareTargetKernelLock(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "asset")
	held, err := acquireAtomicCASLock(target, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	have, err := held.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target+".aoci-cas.intent", []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := tryKernelLock
	t.Cleanup(func() { tryKernelLock = previous })
	stopped := errors.New("target lock is held")
	tryKernelLock = func(file *os.File) (bool, error) {
		seen, err := file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(have, seen) {
			t.Fatalf("CAS operation picked a different lock: %s", file.Name())
		}
		if busy, err := previous(file); !busy || err != nil {
			t.Fatalf("CAS operation did not see a busy kernel lock: busy=%v err=%v", busy, err)
		}
		return false, stopped
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, t.TempDir())
	}
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"create", func() error { return AtomicCreateCAS(target, []byte("new")) }},
		{"move", func() error { return AtomicMoveCAS(target, filepath.Join(dir, "backup"), "old") }},
		{"write", func() error { return AtomicWriteCAS(target, []byte("new"), "old") }},
		{"recover", func() error { return RecoverAtomicWriteCAS(target) }},
		{"settle", func() error { _, err := SettlePendingAtomicWriteCASDeleteOnly(target); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); !errors.Is(err, stopped) {
				t.Fatalf("operation bypassed the target lock: %v", err)
			}
		})
	}
}

func TestAtomicCASLockSurvivesTransactionDirectoryCleanup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".aoci", "transactions", "entries-test", "staging")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "00.post")
	held, err := acquireAtomicCASLock(target, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireAtomicCASLock(target, 0); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("staging cleanup discarded the CAS lock: %v", err)
	}
}
