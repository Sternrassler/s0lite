//go:build linux

package core

import "syscall"

// coreDupFD dupliziert den Dateideskriptor oldfd auf newfd.
func coreDupFD(oldfd, newfd int) error {
	return syscall.Dup3(oldfd, newfd, 0)
}
