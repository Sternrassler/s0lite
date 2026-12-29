package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func (s *Store) retentionDays() int {
	if s == nil || s.Config == nil {
		return 0
	}
	raw, ok := s.Config.Get("chat", "retention_days")
	if !ok || raw == nil {
		return 0
	}
	switch v := raw.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}

// ApplyRetention bereinigt alte Chats gemäß chat.retention_days (> 0) in config.json (NFR-B5).
func (s *Store) ApplyRetention() (int, error) {
	days := s.retentionDays()
	if days <= 0 {
		return 0, nil
	}
	return s.Cleanup(days)
}

func (s *Store) onKernelStartRetention(_ *core.Call) error {
	if _, err := s.ApplyRetention(); err != nil {
		core.ResolveUI(s.UI).Write(fmt.Sprintf("Warnung: Chat-Retention fehlgeschlagen: %v\n", err), core.WriteOptions{})
		return nil
	}
	return nil
}

func acquireActiveLockFile(dir string) (*os.File, bool) {
	if dir == "" {
		return nil, true
	}
	lockPath := filepath.Join(dir, ".active.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, false
	}
	fInfo, fErr := f.Stat()
	pInfo, pErr := os.Stat(lockPath)
	if fErr != nil || pErr != nil || !os.SameFile(fInfo, pInfo) {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, false
	}
	return f, true
}

func (s *Store) acquireActiveLockLocked(dir string) bool {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if dir == "" {
		return true
	}
	if s.lockFile != nil {
		return true
	}
	f, ok := acquireActiveLockFile(dir)
	if !ok {
		return false
	}
	s.lockFile = f
	return true
}

func (s *Store) releaseActiveLockLocked() {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if s.lockFile != nil {
		_ = syscall.Flock(int(s.lockFile.Fd()), syscall.LOCK_UN)
		_ = s.lockFile.Close()
		s.lockFile = nil
	}
}

func isChatLocked(dir string) bool {
	lockPath := filepath.Join(dir, ".active.lock")
	f, err := os.Open(lockPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func tryAcquireExclusiveLock(dir string) (*os.File, bool, error) {
	lockPath := filepath.Join(dir, ".active.lock")
	_, metaErr := os.Stat(filepath.Join(dir, "meta.json"))
	_, msgErr := os.Stat(filepath.Join(dir, "messages.jsonl"))
	flags := os.O_RDWR
	if metaErr == nil || msgErr == nil {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(lockPath, flags, 0o600)
	if err != nil {
		if (flags&os.O_CREATE) == 0 && errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return f, true, nil
}

func isChatStillOld(id, dir string, cutoff, preLockModTime time.Time) bool {
	sum, ok := readChatSummary(id, dir)
	var lastActive time.Time
	if ok && !sum.Updated.IsZero() {
		lastActive = sum.Updated
	} else if !preLockModTime.IsZero() {
		lastActive = preLockModTime
	} else if info, err := os.Stat(dir); err == nil {
		lastActive = info.ModTime()
	}
	return !lastActive.IsZero() && lastActive.Before(cutoff)
}

func (s *Store) hasActiveLock() bool {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	return s.lockFile != nil
}
