//go:build !windows

package webui

import (
	"os"
	"syscall"
	"testing"
)

// fileInode identifies a file's content generation: accountlogin.Save writes
// through an atomic rename, so a second write lands on a different inode.
func fileInode(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat %s: no syscall.Stat_t", path)
	}
	return st.Ino
}
