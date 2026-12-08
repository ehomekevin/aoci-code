//go:build !darwin && !linux && !windows

package fs

import "os"

func openKernelLock(string, bool) (*os.File, error) { return nil, ErrLockUnsupported }
func tryKernelLockPlatform(*os.File) (bool, error)  { return false, ErrLockUnsupported }
func checkKernelLockFilesystem(*os.File) error      { return ErrLockUnsupported }
