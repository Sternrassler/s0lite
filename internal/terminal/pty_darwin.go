//go:build darwin

package terminal

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	defaultPTYRows uint16 = 25
	defaultPTYCols uint16 = 80

	ioctlTIOCPTYGRANT uintptr = 0x20007454
	ioctlTIOCPTYUNLK  uintptr = 0x20007452
	ioctlTIOCPTYGNAME uintptr = 0x40807453
)

type ptyWinsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// SpawnConfig beschreibt Kommando, Argumente, Arbeitsverzeichnis, Umgebung und Marker
// vor dem Start eines PTY-Prozesses und kann über den Hook "terminal.spawn" angepasst werden.
type SpawnConfig struct {
	Command string
	Args    []string
	Dir     string
	Env     []string
	Marker  string
}

// PTY kapselt ein geöffnetes Master-/Slave-PTY-Paar inklusive gestartetem Kindprozess.
type PTY struct {
	Master    *os.File
	SlavePath string
	Marker    string
	MarkerRe  *regexp.Regexp
	Config    SpawnConfig
	Cmd       *exec.Cmd
	PID       int

	waitDone  chan struct{}
	waitErr   error
	closeOnce sync.Once
}

// NewMarker erzeugt einen eindeutigen Shell-Prompt-Marker der Form "[s0:<8-hex-chars>:".
func NewMarker() (string, error) {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("Marker-Zufallsbytes fehlgeschlagen: %w", err)
	}
	return "[s0:" + hex.EncodeToString(buf[:]) + ":", nil
}

// MarkerRegex kompiliert den Exit-Code-Suchausdruck \Q<marker>\E(\d+)\]$.
func MarkerRegex(marker string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(marker) + `(\d+)\]$`)
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := entry[:eq]
		if key == "PROMPT_COMMAND" {
			continue
		}
		if _, replaced := overrides[key]; replaced {
			continue
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func openPTY() (master *os.File, slave *os.File, slavePath string, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, "", fmt.Errorf("/dev/ptmx öffnen: %w", err)
	}
	cleanup := func(cause error) (*os.File, *os.File, string, error) {
		if slave != nil {
			_ = slave.Close()
		}
		_ = master.Close()
		return nil, nil, "", cause
	}

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYGRANT, 0); errno != 0 {
		return cleanup(fmt.Errorf("TIOCPTYGRANT: %w", errno))
	}

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYUNLK, 0); errno != 0 {
		return cleanup(fmt.Errorf("TIOCPTYUNLK: %w", errno))
	}

	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		return cleanup(fmt.Errorf("TIOCPTYGNAME: %w", errno))
	}
	nulIdx := bytes.IndexByte(nameBuf[:], 0)
	if nulIdx < 0 {
		return cleanup(errors.New("TIOCPTYGNAME: Slave-Pfad nicht NUL-terminiert"))
	}
	slavePath = string(nameBuf[:nulIdx])
	if slavePath == "" {
		return cleanup(errors.New("TIOCPTYGNAME: leerer Slave-Pfad"))
	}

	slave, err = os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return cleanup(fmt.Errorf("%s öffnen: %w", slavePath, err))
	}

	var tios syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, slave.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&tios))); errno != 0 {
		return cleanup(fmt.Errorf("TIOCGETA: %w", errno))
	}
	tios.Lflag &^= syscall.ECHO
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, slave.Fd(), syscall.TIOCSETA, uintptr(unsafe.Pointer(&tios))); errno != 0 {
		return cleanup(fmt.Errorf("TIOCSETA: %w", errno))
	}

	ws := ptyWinsize{
		Row: defaultPTYRows,
		Col: defaultPTYCols,
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, slave.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws))); errno != 0 {
		return cleanup(fmt.Errorf("TIOCSWINSZ: %w", errno))
	}

	return master, slave, slavePath, nil
}

// SpawnPTY öffnet ein konfiguriertes Darwin-PTY (ECHO aus, 80x25), löst den Hook "terminal.spawn"
// aus und startet die konfigurierte Shell in eigener Session (Setsid + Setctty).
func SpawnPTY(ctx context.Context, hooks *core.HookRegistry, dir string) (*PTY, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	marker, err := NewMarker()
	if err != nil {
		return nil, err
	}
	workDir := strings.TrimSpace(dir)
	if workDir == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			workDir = wd
		}
	}

	cfg := &SpawnConfig{
		Command: "bash",
		Args:    []string{"--noprofile", "--norc", "--noediting"},
		Dir:     workDir,
		Env: mergeEnv(core.SanitizedChildEnv(nil), map[string]string{
			"PS1":       marker + "$?]",
			"PS2":       "",
			"HISTFILE":  "/dev/null",
			"PAGER":     "cat",
			"GIT_PAGER": "cat",
		}),
		Marker: marker,
	}

	startFn := func(_ context.Context, c *core.Call) (any, error) {
		active := cfg
		if c != nil && len(c.Args) > 0 {
			if updated, ok := c.Args[0].(*SpawnConfig); ok && updated != nil {
				active = updated
			}
		}
		if strings.TrimSpace(active.Command) == "" {
			return nil, errors.New("terminal.spawn: Kommando darf nicht leer sein")
		}
		if strings.TrimSpace(active.Marker) == "" {
			active.Marker = marker
		}

		master, slave, slavePath, err := openPTY()
		if err != nil {
			return nil, err
		}

		cmd := exec.Command(active.Command, active.Args...)
		cmd.Dir = active.Dir
		cmd.Env = append([]string(nil), active.Env...)
		cmd.Stdin = slave
		cmd.Stdout = slave
		cmd.Stderr = slave
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setsid:  true,
			Setctty: true,
			Ctty:    0,
		}

		if err := cmd.Start(); err != nil {
			_ = slave.Close()
			_ = master.Close()
			return nil, fmt.Errorf("Shell-Start fehlgeschlagen: %w", err)
		}
		_ = slave.Close()

		waitDone := make(chan struct{})
		p := &PTY{
			Master:    master,
			SlavePath: slavePath,
			Marker:    active.Marker,
			MarkerRe:  MarkerRegex(active.Marker),
			Config: SpawnConfig{
				Command: active.Command,
				Args:    append([]string(nil), active.Args...),
				Dir:     active.Dir,
				Env:     append([]string(nil), active.Env...),
				Marker:  active.Marker,
			},
			Cmd:      cmd,
			PID:      cmd.Process.Pid,
			waitDone: waitDone,
		}
		go func() {
			p.waitErr = cmd.Wait()
			close(waitDone)
		}()
		return p, nil
	}

	if hooks != nil {
		res, err := hooks.InvokeContext(ctx, "terminal.spawn", startFn, cfg)
		if err != nil {
			return nil, err
		}
		p, ok := res.(*PTY)
		if !ok || p == nil {
			return nil, errors.New("terminal.spawn lieferte kein gültiges PTY")
		}
		return p, nil
	}

	res, err := startFn(ctx, nil)
	if err != nil {
		return nil, err
	}
	return res.(*PTY), nil
}

// WaitDone gibt einen Kanal zurück, der geschlossen wird, sobald der Kindprozess beendet wurde.
func (p *PTY) WaitDone() <-chan struct{} {
	if p == nil || p.waitDone == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return p.waitDone
}

// Close beendet die Prozessgruppe (SIGHUP, nach kurzer Wartezeit SIGKILL) und schließt das Master-FD.
func (p *PTY) Close() error {
	if p == nil {
		return nil
	}
	var closeErr error
	p.closeOnce.Do(func() {
		if p.PID > 0 {
			_ = syscall.Kill(-p.PID, syscall.SIGHUP)
			if p.waitDone != nil {
				select {
				case <-p.waitDone:
				case <-time.After(150 * time.Millisecond):
					_ = syscall.Kill(-p.PID, syscall.SIGKILL)
					<-p.waitDone
				}
			}
		}
		if p.Master != nil {
			closeErr = p.Master.Close()
		}
	})
	return closeErr
}
