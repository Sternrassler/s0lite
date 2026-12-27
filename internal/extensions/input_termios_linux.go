//go:build linux

package extensions

import "syscall"

const (
	ioctlTermiosGet uintptr = syscall.TCGETS
	ioctlTermiosSet uintptr = syscall.TCSETS
)
