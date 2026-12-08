package fs

import (
	"os"

	"golang.org/x/sys/unix"
)

func checkKernelLockFilesystem(file *os.File) error {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return err
	}
	if stat.Flags&unix.MNT_LOCAL == 0 {
		return ErrLockUnsupported
	}
	return nil
}
