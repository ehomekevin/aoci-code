// Index writers and per-target CAS use the same kernel-backed lock protocol.
package fs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const DefaultLockTimeout = 10 * time.Second
const lockRetryInterval = 25 * time.Millisecond

var (
	ErrLockTimeout     = errors.New("index_lock_timeout")
	ErrLockUnsafe      = errors.New("lock_identity_unsafe")
	ErrLockUnsupported = errors.New("kernel_lock_unsupported")
)

type LockTimeoutError struct {
	Timeout  time.Duration
	LockPath string
}

func (e *LockTimeoutError) Unwrap() error { return ErrLockTimeout }

func (e *LockTimeoutError) Error() string {
	return fmt.Sprintf("%s (%s): %s held by another writer", ErrLockTimeout, e.Timeout, e.LockPath)
}

// Lock keeps the operating system lock alive until Release or process exit.
type Lock struct {
	file *os.File
	once sync.Once
	err  error
}

func (l *Lock) Release() error {
	l.once.Do(func() { l.err = l.file.Close() })
	return l.err
}

func AcquireIndexLock(root string) (*Lock, error) {
	dir, err := EnsureDirInRoot(root, ".aoci", 0755)
	if err != nil {
		return nil, err
	}
	return acquireLockWith(filepath.Join(dir, "lock"), DefaultLockTimeout)
}

var tryKernelLock = tryKernelLockPlatform

func acquireLockWith(anchor string, timeout time.Duration) (*Lock, error) {
	mutex := anchor + ".mutex"
	anchorInfo, err := lockFileInfo(anchor)
	if err != nil {
		return nil, err
	}
	if _, err := lockFileInfo(mutex); err != nil {
		return nil, err
	}
	file, err := openKernelLock(mutex, anchorInfo == nil)
	if err != nil {
		if anchorInfo != nil && os.IsNotExist(err) {
			return nil, unsafeLockPath(mutex)
		}
		return nil, fmt.Errorf("%s: %w", mutex, err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = file.Close()
		}
	}()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 || anchorInfo != nil && !os.SameFile(anchorInfo, info) {
		return nil, unsafeLockPath(mutex)
	}
	if err := checkKernelLockFilesystem(file); err != nil {
		return nil, fmt.Errorf("%s: %w", mutex, err)
	}
	deadline := time.Now().Add(timeout)
	for {
		busy, err := tryKernelLock(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", mutex, err)
		}
		if !busy {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, &LockTimeoutError{Timeout: timeout, LockPath: mutex}
		}
		time.Sleep(min(remaining, lockRetryInterval))
	}
	if err := matchLockFile(mutex, info); err != nil {
		return nil, err
	}
	// A second name pins the locked inode if an external writer replaces either name.
	if _, err := os.Lstat(anchor); os.IsNotExist(err) {
		if err := os.Link(mutex, anchor); err != nil && !os.IsExist(err) {
			return nil, fmt.Errorf("%s: %w", anchor, err)
		}
	}
	if err := matchLockFile(anchor, info); err != nil {
		return nil, err
	}
	if err := matchLockFile(mutex, info); err != nil {
		return nil, err
	}

	keep = true
	return &Lock{file: file}, nil
}

func lockFileInfo(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return nil, unsafeLockPath(path)
	}
	return info, nil
}

func matchLockFile(path string, held os.FileInfo) error {
	info, err := lockFileInfo(path)
	if err != nil {
		return err
	}
	if info == nil || !os.SameFile(info, held) {
		return unsafeLockPath(path)
	}
	return nil
}

func unsafeLockPath(path string) error {
	return fmt.Errorf("%w: %s", ErrLockUnsafe, path)
}
