//go:build darwin

package core

import "syscall"

// DupFD dupliziert den Dateideskriptor oldfd auf newfd.
func DupFD(oldfd, newfd int) error {
	return syscall.Dup2(oldfd, newfd)
}
