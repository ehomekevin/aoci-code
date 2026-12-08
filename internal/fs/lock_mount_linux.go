package fs

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func checkKernelLockFilesystem(file *os.File) error {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return err
	}
	switch stat.Type {
	case unix.EXT4_SUPER_MAGIC, unix.TMPFS_MAGIC, unix.OVERLAYFS_SUPER_MAGIC,
		unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.F2FS_SUPER_MAGIC:
		return nil
	}
	return fmt.Errorf("%w: filesystem type %#x", ErrLockUnsupported, stat.Type)
}
