package fsutil

import "testing"

func TestDiskFreeBytesTempDir(t *testing.T) {
	dir := t.TempDir()
	free, err := DiskFreeBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if free <= 0 {
		t.Fatalf("free=%d", free)
	}
}
