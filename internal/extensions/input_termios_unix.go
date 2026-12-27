//go:build linux || darwin

package extensions

import (
	"syscall"
	"unsafe"
)

type termiosState struct {
	orig syscall.Termios
}

func enableRawMode(fd uintptr) (*termiosState, error) {
	var orig syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, ioctlTermiosGet, uintptr(unsafe.Pointer(&orig))); errno != 0 {
		return nil, errno
	}
	raw := orig
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, ioctlTermiosSet, uintptr(unsafe.Pointer(&raw))); errno != 0 {
		return nil, errno
	}
	return &termiosState{orig: orig}, nil
}

func restoreTermios(fd uintptr, state *termiosState) error {
	if state == nil {
		return nil
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, ioctlTermiosSet, uintptr(unsafe.Pointer(&state.orig))); errno != 0 {
		return errno
	}
	return nil
}
