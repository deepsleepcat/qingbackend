package testutil

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// TempDir retries Windows ERROR_DIR_NOT_EMPTY before testing's final parent cleanup.
// Resource closers registered after this call still run before directory removal.
func TempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			err := os.RemoveAll(dir)
			if err == nil {
				return
			}
			if runtime.GOOS != "windows" || !errors.Is(err, syscall.Errno(145)) || time.Now().After(deadline) {
				t.Errorf("清理隔离测试目录失败: %v", err)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	return dir
}
