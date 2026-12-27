//go:build darwin

package terminal

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	ioctlTIOCPTYGRANT uintptr = 0x20007454
	ioctlTIOCPTYUNLK  uintptr = 0x20007452
	ioctlTIOCPTYGNAME uintptr = 0x40807453

	ioctlTermiosGet     uintptr = syscall.TIOCGETA
	ioctlTermiosSet     uintptr = syscall.TIOCSETA
	ioctlTermiosGetName         = "TIOCGETA"
	ioctlTermiosSetName         = "TIOCSETA"
)

func unlockAndSlavePath(master *os.File) (string, error) {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYGRANT, 0); errno != 0 {
		return "", fmt.Errorf("TIOCPTYGRANT: %w", errno)
	}

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYUNLK, 0); errno != 0 {
		return "", fmt.Errorf("TIOCPTYUNLK: %w", errno)
	}

	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		return "", fmt.Errorf("TIOCPTYGNAME: %w", errno)
	}
	nulIdx := bytes.IndexByte(nameBuf[:], 0)
	if nulIdx < 0 {
		nulIdx = len(nameBuf)
	}
	slavePath := string(nameBuf[:nulIdx])
	if slavePath == "" {
		return "", errors.New("TIOCPTYGNAME: leerer Slave-Pfad")
	}
	return slavePath, nil
}
