//go:build linux

package terminal

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	ioctlTIOCGPTN   uintptr = 0x80045430
	ioctlTIOCSPTLCK uintptr = 0x40045431

	ioctlTermiosGet     uintptr = syscall.TCGETS
	ioctlTermiosSet     uintptr = syscall.TCSETS
	ioctlTermiosGetName         = "TCGETS"
	ioctlTermiosSetName         = "TCSETS"
)

func unlockAndSlavePath(master *os.File) (string, error) {
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		return "", fmt.Errorf("TIOCSPTLCK: %w", errno)
	}

	var ptyNum uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCGPTN, uintptr(unsafe.Pointer(&ptyNum))); errno != 0 {
		return "", fmt.Errorf("TIOCGPTN: %w", errno)
	}
	return fmt.Sprintf("/dev/pts/%d", ptyNum), nil
}
