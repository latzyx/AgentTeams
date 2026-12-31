package oss

import (
	"runtime"
	"testing"
)

// requirePOSIXShellScript skips tests whose fake mc binary is a POSIX shell
// script, which Windows cannot execute directly.
func requirePOSIXShellScript(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake mc is a POSIX shell script and cannot execute on Windows")
	}
}
