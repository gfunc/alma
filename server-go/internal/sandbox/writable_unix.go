//go:build unix

package sandbox

import "syscall"

func dirWritableByUser(dir string) bool {
	return syscall.Access(dir, 2) == nil // 2 is POSIX W_OK; syscall omits the constant.
}
