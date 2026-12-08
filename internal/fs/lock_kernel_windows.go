package fs

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func openKernelLock(path string, create bool) (*os.File, error) {
	nativePath := path
	if !strings.HasPrefix(path, `\\?\`) {
		if networkPath, ok := strings.CutPrefix(path, `\\`); ok {
			nativePath = `\\?\UNC\` + networkPath
		} else {
			nativePath = `\\?\` + path
		}
	}
	name, err := windows.UTF16PtrFromString(nativePath)
	if err != nil {
		return nil, err
	}
	mode := uint32(windows.OPEN_EXISTING)
	if create {
		mode = windows.OPEN_ALWAYS
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		mode, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	if err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(handle)
		if err != nil {
			return nil, err
		}
		return nil, unsafeLockPath(path)
	}
	return os.NewFile(uintptr(handle), path), nil
}

func tryKernelLockPlatform(file *os.File) (bool, error) {
	var offset windows.Overlapped
	err := windows.LockFileEx(windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
	switch {
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return true, nil
	case errors.Is(err, windows.ERROR_NOT_SUPPORTED), errors.Is(err, windows.ERROR_INVALID_FUNCTION):
		return false, fmt.Errorf("%w: %w", ErrLockUnsupported, err)
	default:
		return false, err
	}
}

func checkKernelLockFilesystem(file *os.File) error {
	handle := windows.Handle(file.Fd())
	path := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(handle, &path[0], uint32(len(path)), 0)
	if err != nil {
		return err
	}
	if n < 7 || n >= uint32(len(path)) || windows.UTF16ToString(path[:4]) != `\\?\` ||
		path[5] != ':' || path[6] != '\\' {
		return ErrLockUnsupported
	}
	drive := []uint16{path[4], ':', '\\', 0}
	switch windows.GetDriveType(&drive[0]) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
	default:
		return ErrLockUnsupported
	}
	var fsName [32]uint16
	if err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, nil,
		&fsName[0], uint32(len(fsName))); err != nil {
		return err
	}
	switch strings.ToUpper(windows.UTF16ToString(fsName[:])) {
	case "NTFS", "REFS":
		return nil
	default:
		return ErrLockUnsupported
	}
}
