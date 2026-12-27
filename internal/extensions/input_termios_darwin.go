//go:build darwin

package extensions

import "syscall"

const (
	ioctlTermiosGet uintptr = syscall.TIOCGETA
	ioctlTermiosSet uintptr = syscall.TIOCSETA
)
