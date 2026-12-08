//go:build darwin || linux

package fs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestKernelLockRejectsSpecialPaths(t *testing.T) {
	for _, suffix := range []string{"", ".mutex"} {
		for _, kind := range []string{"symlink", "FIFO", "directory"} {
			t.Run(kind+":"+suffix, func(t *testing.T) {
				anchor := filepath.Join(t.TempDir(), "lock")
				path := anchor + suffix
				var err error
				switch kind {
				case "symlink":
					target := filepath.Join(filepath.Dir(path), "empty")
					if err := os.WriteFile(target, nil, 0600); err != nil {
						t.Fatal(err)
					}
					err = os.Symlink(target, path)
				case "FIFO":
					err = unix.Mkfifo(path, 0600)
				case "directory":
					err = os.Mkdir(path, 0700)
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := acquireLockWith(anchor, 0); !errors.Is(err, ErrLockUnsafe) {
					t.Fatalf("%s was not rejected as unsafe: %v", path, err)
				}
			})
		}
	}
}

func TestKernelLockRejectsReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	anchor := filepath.Join(dir, "lock")
	if _, err := acquireLockWith(anchor, DefaultLockTimeout); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read-only directory should produce a permission error immediately: %v", err)
	}
	if _, err := os.Lstat(anchor); !os.IsNotExist(err) {
		t.Fatalf("created an anchor in read-only directory: %v", err)
	}
}

func TestKernelOpenDoesNotFollowSymlink(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "lock.mutex")
	if err := os.WriteFile(target, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if file, err := openKernelLock(link, true); !errors.Is(err, unix.ELOOP) {
		if file != nil {
			_ = file.Close()
		}
		t.Fatalf("a symlink substituted after inspection was opened: %v", err)
	}
}
