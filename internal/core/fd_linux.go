//go:build linux

package core

import "syscall"

// DupFD dupliziert den Dateideskriptor oldfd auf newfd.
func DupFD(oldfd, newfd int) error {
	return syscall.Dup3(oldfd, newfd, 0)
}
