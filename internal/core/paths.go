package core

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

var (
	dirLocksMu sync.Mutex
	dirLocks   = make(map[string]*sync.Mutex)
)

func getDirMutex(dir string) *sync.Mutex {
	clean := absClean(dir)
	dirLocksMu.Lock()
	defer dirLocksMu.Unlock()
	m, ok := dirLocks[clean]
	if !ok {
		m = &sync.Mutex{}
		dirLocks[clean] = m
	}
	return m
}

// withDirLock schützt Dateisystemoperationen in dir mit einem In-Process-Mutex
// sowie einem exklusiven flock auf das Verzeichnis.
func withDirLock(dir string, fn func() error) error {
	clean := absClean(dir)
	m := getDirMutex(clean)
	m.Lock()
	defer m.Unlock()

	if err := os.MkdirAll(clean, 0o700); err != nil {
		return err
	}
	f, err := os.Open(clean)
	if err != nil {
		return err
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()

	return fn()
}

func userHomeDir() string {
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return filepath.Clean(h)
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return filepath.Clean(h)
	}
	return "."
}

func absClean(path string) string {
	if path == "" {
		if wd, err := os.Getwd(); err == nil {
			return filepath.Clean(wd)
		}
		return "."
	}
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

func samePath(a, b string) bool {
	ca := absClean(a)
	cb := absClean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	if errA == nil && errB == nil {
		return filepath.Clean(ra) == filepath.Clean(rb)
	}
	return false
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// Home liefert das Basisverzeichnis von s0lite ($S0LITE_HOME oder ~/.s0lite).
func Home() string {
	if env := strings.TrimSpace(os.Getenv("S0LITE_HOME")); env != "" {
		return absClean(env)
	}
	return filepath.Join(userHomeDir(), ".s0lite")
}

// Personal liefert den persönlichen Konfigurationsordner für folder unter <HOME>/config/.
// Für "" oder "/" wird der globale Root <HOME>/config/.s0lite zurückgegeben.
func Personal(folder string) string {
	home := Home()
	trimmed := strings.TrimSpace(folder)
	if trimmed == "" || filepath.Clean(trimmed) == string(filepath.Separator) {
		return filepath.Join(home, "config", ".s0lite")
	}
	abs := absClean(trimmed)
	if abs == string(filepath.Separator) {
		return filepath.Join(home, "config", ".s0lite")
	}
	rel := strings.TrimPrefix(filepath.ToSlash(abs), "/")
	if rel == "" {
		return filepath.Join(home, "config", ".s0lite")
	}
	return filepath.Join(home, "config", filepath.FromSlash(rel), ".s0lite")
}

// Projects durchläuft alle Verzeichnisse von cwd aufwärts bis / und gibt
// diejenigen (nächstgelegener zuerst) zurück, die AGENTS.md, .s0lite/ (!= HOME)
// oder .agents/skills (!= ~/.agents/skills) enthalten.
func Projects(cwd string) []string {
	dir := absClean(cwd)
	home := Home()
	userAgentsSkills := filepath.Join(userHomeDir(), ".agents", "skills")

	var result []string
	for {
		hasAgentsMD := isFile(filepath.Join(dir, "AGENTS.md"))

		dotS0lite := filepath.Join(dir, ".s0lite")
		hasS0lite := isDir(dotS0lite) && !samePath(dotS0lite, home)

		dotAgentsSkills := filepath.Join(dir, ".agents", "skills")
		hasAgentsSkills := isDir(dotAgentsSkills) && !samePath(dotAgentsSkills, userAgentsSkills)

		if hasAgentsMD || hasS0lite || hasAgentsSkills {
			result = append(result, dir)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return result
}

func trustFilePath() string {
	return filepath.Join(Home(), "trust.json")
}

func readTrustMapUnlocked(path string) (map[string]*bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]*bool{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]*bool{}, nil
	}
	var out map[string]*bool
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("ungültige trust.json: Top-Level-JSON-Objekt erwartet")
	}
	return out, nil
}

// Trust liest den Vertrauensstatus für project aus <HOME>/trust.json unter flock.
// nil bedeutet ungefragt.
func Trust(project string) (*bool, error) {
	key := absClean(project)
	home := Home()
	var res *bool

	err := withDirLock(home, func() error {
		m, err := readTrustMapUnlocked(trustFilePath())
		if err != nil {
			return err
		}
		if v, ok := m[key]; ok && v != nil {
			val := *v
			res = &val
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// SetTrust speichert den Vertrauensstatus für project atomar in <HOME>/trust.json unter flock.
func SetTrust(project string, trusted bool) error {
	key := absClean(project)
	home := Home()

	return withDirLock(home, func() error {
		path := trustFilePath()
		m, err := readTrustMapUnlocked(path)
		if err != nil {
			return err
		}
		val := trusted
		m[key] = &val
		encoded, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		encoded = append(encoded, '\n')
		return atomicWriteFile(path, encoded, 0o600)
	})
}

func isTrustedProject(dir string) bool {
	v, err := Trust(dir)
	return err == nil && v != nil && *v
}

// Roots liefert existierende Konfigurations- und optional Skill-Roots von cwd
// aufwärts bis / (nächstgelegener Root zuerst).
func Roots(cwd string, includeSkills bool) []string {
	dir := absClean(cwd)
	home := Home()
	userAgents := filepath.Join(userHomeDir(), ".agents")

	seen := make(map[string]struct{})
	var roots []string
	addIfDir := func(p string) {
		clean := absClean(p)
		if _, exists := seen[clean]; exists {
			return
		}
		if isDir(clean) {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}

	for {
		addIfDir(Personal(dir))

		dotS0lite := filepath.Join(dir, ".s0lite")
		if !samePath(dotS0lite, home) && isDir(dotS0lite) && isTrustedProject(dir) {
			addIfDir(dotS0lite)
		}

		if includeSkills {
			dotAgents := filepath.Join(dir, ".agents")
			if !samePath(dotAgents, userAgents) && isDir(dotAgents) && isTrustedProject(dir) {
				addIfDir(dotAgents)
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	if includeSkills {
		addIfDir(userAgents)
	}

	return roots
}

// CommandPath ermittelt den Shell-Aufruf (s0 oder s0lite im PATH, falls auf das
// aktuelle Binary zeigend, sonst os.Executable).
// Hinweis: Im Paket core heißt die Funktion CommandPath, um Namenskonflikte
// mit dem Typ Command zu vermeiden.
func CommandPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "s0lite"
	}
	exeInfo, exeStatErr := os.Stat(exe)

	for _, candidate := range []string{"s0", "s0lite"} {
		found, lookErr := exec.LookPath(candidate)
		if lookErr != nil {
			continue
		}
		if samePath(found, exe) {
			return candidate
		}
		if exeStatErr == nil {
			if foundInfo, err := os.Stat(found); err == nil && os.SameFile(exeInfo, foundInfo) {
				return candidate
			}
		}
	}
	return exe
}

func atomicWriteFile(path string, data []byte, defaultPerm os.FileMode) error {
	return atomicWriteFileWithMode(path, data, defaultPerm, true)
}

func atomicWriteFileFixedMode(path string, data []byte, perm os.FileMode) error {
	return atomicWriteFileWithMode(path, data, perm, false)
}

func atomicWriteFileWithMode(path string, data []byte, defaultPerm os.FileMode, preservePerm bool) error {
	perm := defaultPerm
	if preservePerm {
		if info, err := os.Stat(path); err == nil {
			perm = info.Mode().Perm()
		}
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
