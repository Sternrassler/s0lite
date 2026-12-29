//go:build darwin

package core

import "syscall"

// coreDupFD dupliziert den Dateideskriptor oldfd auf newfd.
func coreDupFD(oldfd, newfd int) error {
	return syscall.Dup2(oldfd, newfd)
}
