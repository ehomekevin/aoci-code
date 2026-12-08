package fs

import (
	"errors"
	"os"
	"testing"
)

func TestKernelLockRejectsProcFilesystem(t *testing.T) {
	file, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := checkKernelLockFilesystem(file); !errors.Is(err, ErrLockUnsupported) {
		t.Fatalf("procfs lock was not rejected: %v", err)
	}
}
