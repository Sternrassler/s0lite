package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
)

var (
	dirLocksMu sync.Mutex
	dirLocks   = make(map[string]*sync.Mutex)
)

func getDirMutex(dir string) *sync.Mutex {
	clean := AbsClean(dir)
	dirLocksMu.Lock()
	defer dirLocksMu.Unlock()
	m, ok := dirLocks[clean]
	if !ok {
		m = &sync.Mutex{}
		dirLocks[clean] = m
	}
	return m
}

func flockExclusive(fd int) error {
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// Locked serialisiert fn für path mit einem In-Process-Mutex sowie einem exklusiven flock.
// Existiert path als Verzeichnis, wird es direkt gesperrt; andernfalls wird eine
// Lock-Datei unter path (Mode 0600, Elternverzeichnis 0700, ohne Symlink-Verfolgung)
// angelegt und exklusiv gesperrt.
func Locked(path string, fn func() error) error {
	if fn == nil {
		return nil
	}
	clean := AbsClean(path)
	m := getDirMutex(clean)
	m.Lock()
	defer m.Unlock()

	var f *os.File
	var err error
	if info, statErr := os.Lstat(clean); statErr == nil && info.IsDir() {
		f, err = os.Open(clean)
	} else {
		if mkErr := os.MkdirAll(filepath.Dir(clean), 0o700); mkErr != nil {
			return mkErr
		}
		f, err = os.OpenFile(clean, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	if err := flockExclusive(int(f.Fd())); err != nil {
		return err
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()

	return fn()
}

// withDirLock schützt Dateisystemoperationen in dir mit einem In-Process-Mutex
// sowie einem exklusiven flock auf das Verzeichnis.
func withDirLock(dir string, fn func() error) error {
	clean := AbsClean(dir)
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
	defer func() { _ = f.Close() }()

	if err := flockExclusive(int(f.Fd())); err != nil {
		return err
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()

	return fn()
}

// UserHomeDir liefert das bereinigte Home-Verzeichnis des aktuellen Nutzers.
func UserHomeDir() string {
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return filepath.Clean(h)
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return filepath.Clean(h)
	}
	return "."
}

// AbsClean liefert einen bereinigten absoluten Pfad (bei leerem Pfad das aktuelle Arbeitsverzeichnis).
func AbsClean(path string) string {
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
	ca := AbsClean(a)
	cb := AbsClean(b)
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
		return AbsClean(env)
	}
	return filepath.Join(UserHomeDir(), ".s0lite")
}

// Personal liefert den persönlichen Konfigurationsordner für folder unter <HOME>/config/.
// Für "" oder "/" wird der globale Root <HOME>/config/.s0lite zurückgegeben.
func Personal(folder string) string {
	home := Home()
	trimmed := strings.TrimSpace(folder)
	if trimmed == "" || filepath.Clean(trimmed) == string(filepath.Separator) {
		return filepath.Join(home, "config", ".s0lite")
	}
	abs := AbsClean(trimmed)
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
	dir := AbsClean(cwd)
	home := Home()
	userAgentsSkills := filepath.Join(UserHomeDir(), ".agents", "skills")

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

// withTrustWriteLock schützt Schreibvorgänge auf <HOME>/trust.json mit einem
// In-Process-Mutex, einem exklusiven flock auf <HOME> sowie (falls vorhanden)
// einem exklusiven flock auf <HOME>/trust.json.
func withTrustWriteLock(home string, fn func() error) error {
	cleanHome := AbsClean(home)
	m := getDirMutex(cleanHome)
	m.Lock()
	defer m.Unlock()

	if err := os.MkdirAll(cleanHome, 0o700); err != nil {
		return err
	}
	dirFile, err := os.Open(cleanHome)
	if err != nil {
		return err
	}
	defer func() { _ = dirFile.Close() }()

	if err := syscall.Flock(int(dirFile.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = syscall.Flock(int(dirFile.Fd()), syscall.LOCK_UN)
	}()

	trustPath := filepath.Join(cleanHome, "trust.json")
	if tf, err := os.Open(trustPath); err == nil {
		defer func() { _ = tf.Close() }()
		if err := syscall.Flock(int(tf.Fd()), syscall.LOCK_EX); err != nil {
			return err
		}
		defer func() {
			_ = syscall.Flock(int(tf.Fd()), syscall.LOCK_UN)
		}()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return fn()
}

// loadTrustMap liest <HOME>/trust.json unter shared flock direkt auf <HOME>/trust.json,
// ohne das Verzeichnis oder die Datei bei fehlendem Bestand anzulegen.
func loadTrustMap() (map[string]*bool, error) {
	cleanHome := AbsClean(Home())
	trustPath := filepath.Join(cleanHome, "trust.json")

	m := getDirMutex(cleanHome)
	m.Lock()
	defer m.Unlock()

	for {
		f, err := os.Open(trustPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return map[string]*bool{}, nil
			}
			return nil, err
		}

		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
			_ = f.Close()
			return nil, err
		}

		fdInfo, statErr := f.Stat()
		pathInfo, pathStatErr := os.Stat(trustPath)
		if statErr != nil || pathStatErr != nil || !os.SameFile(fdInfo, pathInfo) {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
			if errors.Is(pathStatErr, os.ErrNotExist) {
				return map[string]*bool{}, nil
			}
			continue
		}

		data, readErr := io.ReadAll(f)
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		if readErr != nil {
			return nil, readErr
		}
		return parseTrustMap(data)
	}
}

func parseTrustMap(data []byte) (map[string]*bool, error) {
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

func readTrustMapUnlocked(path string) (map[string]*bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]*bool{}, nil
		}
		return nil, err
	}
	return parseTrustMap(data)
}

func CanonicalPath(path string) string {
	clean := AbsClean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(resolved))
			for _, t := range slices.Backward(tail) {
				parts = append(parts, t)
			}
			return filepath.Join(parts...)
		}
	}
}

func lookupTrustInMap(trustMap map[string]*bool, dir string) (*bool, bool) {
	if trustMap == nil {
		return nil, false
	}
	canon := CanonicalPath(dir)
	if v, ok := trustMap[canon]; ok && v != nil {
		return v, true
	}
	return nil, false
}

// Trust liest den Vertrauensstatus für project aus <HOME>/trust.json unter flock,
// ohne das HOME-Verzeichnis bei reinem Lesen anzulegen. nil bedeutet ungefragt.
// Die Prüfung erfolgt fail-closed ausschließlich über den kanonischen Pfad
// (aufgelöste Symlinks), sodass umgebogene oder nachträglich durch Symlinks
// ersetzte Projektpfade kein Vertrauen erben.
func Trust(project string) (*bool, error) {
	m, err := loadTrustMap()
	if err != nil {
		return nil, err
	}
	if v, ok := lookupTrustInMap(m, project); ok {
		val := *v
		return &val, nil
	}
	return nil, nil
}

// SetTrust speichert den Vertrauensstatus für project atomar in <HOME>/trust.json unter flock.
// Ein eventuell vorhandener Alt-Schlüssel unter dem nicht-kanonischen Pfad wird dabei
// auf den kanonischen Schlüssel migriert.
func SetTrust(project string, trusted bool) error {
	clean := AbsClean(project)
	key := CanonicalPath(project)
	home := Home()

	return withTrustWriteLock(home, func() error {
		path := trustFilePath()
		m, err := readTrustMapUnlocked(path)
		if err != nil {
			return err
		}
		if clean != key {
			delete(m, clean)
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

func isTrustedInMap(trustMap map[string]*bool, dir string) bool {
	v, ok := lookupTrustInMap(trustMap, dir)
	return ok && *v
}

func NewLazyTrustChecker() func(dir string) bool {
	loaded := false
	var trustMap map[string]*bool
	return func(dir string) bool {
		if !loaded {
			loaded = true
			m, err := loadTrustMap()
			if err == nil {
				trustMap = m
			}
		}
		return isTrustedInMap(trustMap, dir)
	}
}

// Roots liefert existierende Konfigurations- und optional Skill-Roots von cwd
// aufwärts bis / (nächstgelegener Root zuerst).
func Roots(cwd string, includeSkills bool) []string {
	dir := AbsClean(cwd)
	home := Home()
	userAgents := filepath.Join(UserHomeDir(), ".agents")

	seen := make(map[string]struct{})
	var roots []string
	addIfDir := func(p string) {
		clean := AbsClean(p)
		if _, exists := seen[clean]; exists {
			return
		}
		if isDir(clean) {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}

	isTrusted := NewLazyTrustChecker()
	for {
		addIfDir(Personal(dir))

		dotS0lite := filepath.Join(dir, ".s0lite")
		if !samePath(dotS0lite, home) && isDir(dotS0lite) && isTrusted(dir) {
			addIfDir(dotS0lite)
		}

		if includeSkills {
			dotAgents := filepath.Join(dir, ".agents")
			if !samePath(dotAgents, userAgents) && isDir(dotAgents) && isTrusted(dir) {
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

var (
	warnedRejectedRootsMu sync.Mutex
	warnedRejectedRoots   = make(map[string]struct{})
)

var rootWarningWriter io.Writer = os.Stderr

func warnRejectedRootOnce(root, reason string) {
	cleanRoot := AbsClean(root)
	key := cleanRoot + "\x00" + reason
	warnedRejectedRootsMu.Lock()
	if _, already := warnedRejectedRoots[key]; already {
		warnedRejectedRootsMu.Unlock()
		return
	}
	warnedRejectedRoots[key] = struct{}{}
	w := rootWarningWriter
	warnedRejectedRootsMu.Unlock()
	if w != nil {
		_, _ = fmt.Fprintf(w, "Warnung: projektlokaler Root %q wurde ignoriert (%s)\n", termtext.SanitizeTerminalText(cleanRoot), termtext.SanitizeTerminalText(reason))
	}
}

// resolveRootForRead gibt den zum Lesen zu verwendenden kanonischen Root-Pfad zurück
// und prüft bei projektlokalen .s0lite/-Roots unmittelbar vor dem Zugriff sowohl das
// ursprüngliche Projektverzeichnis als auch den kanonischen Zielpfad auf Vertrauen
// (TOCTOU-Härtung gegen Symlink-Austausch). Abgewiesene Roots melden einmalig eine
// Warnung auf stderr, damit verworfenes Config/.env/Prompts/Plugins nachvollziehbar bleiben.
func resolveRootForRead(root, home string, isTrusted func(string) bool) (string, bool) {
	if isPersonalRoot(root, home) {
		return AbsClean(root), true
	}
	cleanRoot := AbsClean(root)
	if !isTrusted(filepath.Dir(cleanRoot)) {
		warnRejectedRootOnce(cleanRoot, "Projektverzeichnis ist nicht vertraut")
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		warnRejectedRootOnce(cleanRoot, "Symlink-Ziel konnte nicht aufgelöst werden")
		return "", false
	}
	canonRoot := filepath.Clean(resolved)
	if filepath.Base(canonRoot) != ".s0lite" || !isDir(canonRoot) {
		warnRejectedRootOnce(cleanRoot, fmt.Sprintf("kanonisches Ziel %q heißt nicht \".s0lite\" oder ist kein Verzeichnis", canonRoot))
		return "", false
	}
	if !isTrusted(filepath.Dir(canonRoot)) {
		warnRejectedRootOnce(cleanRoot, fmt.Sprintf("kanonisches Ziel %q ist nicht vertraut", canonRoot))
		return "", false
	}
	return canonRoot, true
}

// CommandPath ermittelt den Shell-Aufruf (s0 oder s0lite im PATH, falls auf das
// aktuelle Binary zeigend, sonst os.Executable).
//
// Dokumentierte Abweichung von der Spezifikation: Die Spezifikation benennt diese
// Funktion "Command()", fordert jedoch im selben Go-Paket internal/core auch den
// Strukturtyp "Command" (internal/core/commands.go). Da Go keine Typ- und
// Funktionsdeklaration desselben Namens im selben Paket erlaubt, lautet der
// Funktionsname unvermeidbar CommandPath.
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

func AtomicWriteFileFixedMode(path string, data []byte, perm os.FileMode) error {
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
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}
