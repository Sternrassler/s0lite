//go:build linux

package tui

import "syscall"

const (
	ioctlTermiosGet uintptr = syscall.TCGETS
	ioctlTermiosSet uintptr = syscall.TCSETS
)
