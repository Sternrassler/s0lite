//go:build darwin

package tui

import "syscall"

const (
	ioctlTermiosGet uintptr = syscall.TIOCGETA
	ioctlTermiosSet uintptr = syscall.TIOCSETA
)
