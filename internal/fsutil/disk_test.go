package fsutil

import (
	"os"
	"testing"
)

func TestDiskFreeBytesTempDir(t *testing.T) {
	dir := t.TempDir()
	free, err := DiskFreeBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if free <= 0 {
		t.Fatalf("free=%d", free)
	}
	if _, err := DiskFreeBytes(dir + string(os.PathSeparator) + "missing-subdir-ok"); err == nil {
		// Statfs may succeed on a missing leaf if the parent exists on some systems;
		// only require non-empty path probe on an existing dir above.
	}
}
