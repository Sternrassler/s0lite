package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/assets"
)

func ParseEnv(content string) map[string]string {
	out := make(map[string]string)
	lines := strings.SplitSeq(content, "\n")
	for rawLine := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export") && len(line) > 6 && (line[6] == ' ' || line[6] == '\t') {
			line = strings.TrimSpace(line[6:])
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(line[:eq])
		if name == "" {
			continue
		}
		valPart := strings.TrimSpace(line[eq+1:])
		out[name] = parseEnvValue(valPart)
	}
	return out
}

func parseEnvValue(s string) string {
	if s == "" {
		return ""
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		var b strings.Builder
		escaped := false
		for i := 1; i < len(s); i++ {
			ch := s[i]
			if quote == '"' && escaped {
				switch ch {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if quote == '"' && ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				return b.String()
			}
			b.WriteByte(ch)
		}
		return b.String()
	}

	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func isPersonalRoot(root, home string) bool {
	personalBase := filepath.Join(absClean(home), "config")
	cleanRoot := absClean(root)
	if samePath(cleanRoot, personalBase) {
		return true
	}
	rel, err := filepath.Rel(personalBase, cleanRoot)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isBlockedEnvKey(name string, fromProject bool) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return true
	}
	switch upper {
	case "HOME", "USERPROFILE", "XDG_CONFIG_HOME", "S0LITE", "S0LITE_HOME", "S0LITE_SESSION",
		"BASH_ENV", "ENV", "IFS", "PROMPT_COMMAND", "NODE_OPTIONS", "PYTHONSTARTUP", "GIT_SSH_COMMAND":
		return true
	}
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
		return true
	}
	if fromProject {
		if strings.HasPrefix(upper, "S0LITE_") || strings.HasPrefix(upper, "GIT_CONFIG_") || strings.HasPrefix(upper, "NPM_CONFIG_") {
			return true
		}
		switch upper {
		case "PATH", "CDPATH", "SHELL", "ZDOTDIR", "PYTHONPATH", "PYTHONHOME", "PYTHONINCLUDE",
			"RUBYOPT", "RUBYLIB", "PERL5OPT", "PERL5LIB", "PERLLIB", "NODE_PATH",
			"GIT_EXEC_PATH", "GIT_ASKPASS", "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE",
			"GIT_PROXY_COMMAND", "GIT_EXTERNAL_DIFF", "GIT_PAGER", "GIT_SSH",
			"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS",
			"LESSOPEN", "LESSCLOSE", "BROWSER",
			"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
			"SSL_CERT_FILE", "SSL_CERT_DIR", "PAGER", "EDITOR", "VISUAL":
			return true
		}
	}
	return false
}

// Env merged .env-Dateien über alle Roots (fernster bis nächster) und LocalDir.
// Kontroll-, Prozess-, Laufzeit- und Netzwerk-Steuervariablen (HOME, S0LITE*, LD_*, DYLD_*,
// BASH_ENV, ENV, IFS, PROMPT_COMMAND, NODE_OPTIONS, PYTHONSTARTUP, GIT_SSH_COMMAND sowie
// Projekt-PATH/Shell-, Proxy-, Zertifikats-, Askpass-, Git-, Java-, Less-, Browser-, NPM-
// und Laufzeitpfad-Variablen) werden aus Sicherheitsgründen ignoriert.
func (c *Config) Env() map[string]string {
	merged := make(map[string]string)
	home := Home()
	isTrusted := NewLazyTrustChecker()
	roots := Roots(c.Cwd, false)
	for _, root := range slices.Backward(roots) {
		safeRoot, ok := resolveRootForRead(root, home, isTrusted)
		if !ok {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(safeRoot, ".env"))
		if err != nil {
			continue
		}
		fromProject := !isPersonalRoot(safeRoot, home)
		for k, v := range ParseEnv(string(raw)) {
			if isBlockedEnvKey(k, fromProject) {
				continue
			}
			merged[k] = v
		}
	}
	if c.LocalDir != "" {
		if raw, err := os.ReadFile(filepath.Join(c.LocalDir, ".env")); err == nil {
			for k, v := range ParseEnv(string(raw)) {
				if isBlockedEnvKey(k, false) {
					continue
				}
				merged[k] = v
			}
		}
	}
	return merged
}

// ApplyEnv ergänzt fehlende Umgebungsvariablen aus .env in os.Environ, ohne
// vor dem Boot gesetzte Variablen (StartedEnv) zu überschreiben.
func (c *Config) ApplyEnv() error {
	envMap := c.Env()

	c.mu.Lock()
	defer c.mu.Unlock()

	startedEnvMu.Lock()
	defer startedEnvMu.Unlock()

	for k := range c.appliedEnv {
		if _, inStarted := c.StartedEnv[k]; inStarted {
			continue
		}
		if _, exists := envMap[k]; !exists {
			if err := os.Unsetenv(k); err != nil {
				return err
			}
			delete(c.appliedEnv, k)
			delete(managedEnv, k)
		}
	}

	for k, v := range envMap {
		if isBlockedEnvKey(k, false) {
			continue
		}
		if _, inStarted := c.StartedEnv[k]; inStarted {
			continue
		}
		if err := os.Setenv(k, v); err != nil {
			return err
		}
		c.appliedEnv[k] = struct{}{}
		entry, exists := managedEnv[k]
		if !exists {
			entry = managedEnvEntry{hadOrig: false}
		}
		entry.currentVal = v
		managedEnv[k] = entry
	}
	return nil
}

// SetEnv schreibt NAME=value mit Dateirechten 0600 in LocalDir/.env oder den globalen Root.
func (c *Config) SetEnv(name, value string) error {
	cleanName := strings.TrimSpace(name)
	if !isValidEnvName(cleanName) {
		return fmt.Errorf("ungültiger Variablenname: %q", name)
	}
	if isBlockedEnvKey(cleanName, false) {
		return fmt.Errorf("gesperrter Variablenname: %q (Steuervariable, aus Sicherheitsgründen nicht über .env setzbar; bitte direkt in der Shell-Umgebung setzen)", cleanName)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("ungültiger Variablenwert für %q: NUL-Byte nicht zulässig", cleanName)
	}

	targetDir := Personal("/")
	if c.LocalDir != "" {
		targetDir = c.LocalDir
	}
	targetFile := filepath.Join(targetDir, ".env")
	formatted := formatEnvLine(cleanName, value)

	err := withDirLock(targetDir, func() error {
		var lines []string
		if raw, err := os.ReadFile(targetFile); err == nil {
			content := strings.TrimSuffix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
			if content != "" {
				lines = strings.Split(content, "\n")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}

		updated := make([]string, 0, len(lines)+1)
		replaced := false
		for _, line := range lines {
			if envLineKey(line) == cleanName {
				if !replaced {
					updated = append(updated, formatted)
					replaced = true
				}
				continue
			}
			updated = append(updated, line)
		}
		if !replaced {
			updated = append(updated, formatted)
		}

		out := strings.Join(updated, "\n") + "\n"
		return AtomicWriteFileFixedMode(targetFile, []byte(out), 0o600)
	})
	if err != nil {
		return err
	}

	c.mu.Lock()
	startedEnvMu.Lock()
	entry, alreadyManaged := managedEnv[cleanName]
	if !alreadyManaged {
		origVal, hadOrig := os.LookupEnv(cleanName)
		entry = managedEnvEntry{
			hadOrig: hadOrig,
			origVal: origVal,
		}
	}
	if err := os.Setenv(cleanName, value); err != nil {
		startedEnvMu.Unlock()
		c.mu.Unlock()
		return err
	}
	entry.currentVal = value
	managedEnv[cleanName] = entry
	c.appliedEnv[cleanName] = struct{}{}
	startedEnvMu.Unlock()
	c.mu.Unlock()
	return nil
}

func envLineKey(rawLine string) string {
	line := strings.TrimSpace(rawLine)
	if line == "" || strings.HasPrefix(line, "#") {
		return ""
	}
	if strings.HasPrefix(line, "export") && len(line) > 6 && (line[6] == ' ' || line[6] == '\t') {
		line = strings.TrimSpace(line[6:])
	}
	eq := strings.IndexByte(line, '=')
	if eq <= 0 {
		return ""
	}
	return strings.TrimSpace(line[:eq])
}

func formatEnvLine(name, value string) string {
	needsQuote := value == "" || strings.ContainsAny(value, " \t#\"'\\$\n\r")
	if !needsQuote {
		return name + "=" + value
	}
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, "\n", `\n`)
	escaped = strings.ReplaceAll(escaped, "\r", `\r`)
	escaped = strings.ReplaceAll(escaped, "\t", `\t`)
	return fmt.Sprintf(`%s="%s"`, name, escaped)
}

// Resolve löst "$NAME" über os.Getenv("NAME") auf; andere Werte bleiben unverändert.
func Resolve(value string) string {
	if !strings.HasPrefix(value, "$") || len(value) <= 1 {
		return value
	}
	name := value[1:]
	if !isValidEnvName(name) {
		return value
	}
	return os.Getenv(name)
}

func isValidEnvName(name string) bool {
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlpha := (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return len(name) > 0
}

func validatePromptName(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("Prompt-Name darf nicht leer sein")
	}
	if name != strings.TrimSpace(name) {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	if strings.ContainsAny(name, `/\:`+"\x00") || filepath.IsAbs(name) {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	if filepath.Base(name) != name {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	return name, nil
}

func readPromptFromDir(promptsDir, fileName string) (string, bool) {
	baseDir := absClean(promptsDir)
	target := filepath.Join(baseDir, fileName)
	rel, err := filepath.Rel(baseDir, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsAny(rel, `/\`) {
		return "", false
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return "", false
	}
	return string(raw), true
}

// Prompt sucht prompts/<name>.md über LocalDir -> Config-Roots -> Plugin-Ordner -> embed.FS.
func (c *Config) Prompt(name string) (string, error) {
	safeName, err := validatePromptName(name)
	if err != nil {
		return "", err
	}
	fileName := safeName + ".md"

	if c.LocalDir != "" {
		if content, ok := readPromptFromDir(filepath.Join(c.LocalDir, "prompts"), fileName); ok {
			return content, nil
		}
	}

	home := Home()
	isTrusted := NewLazyTrustChecker()
	for _, root := range Roots(c.Cwd, false) {
		safeRoot, ok := resolveRootForRead(root, home, isTrusted)
		if !ok {
			continue
		}
		if content, ok := readPromptFromDir(filepath.Join(safeRoot, "prompts"), fileName); ok {
			return content, nil
		}
	}

	c.mu.RLock()
	pluginDirs := append([]string(nil), c.PluginDirs...)
	reg := c.plugins
	c.mu.RUnlock()

	if reg != nil {
		for _, folder := range reg.Folders("prompts") {
			if content, ok := readPromptFromDir(folder, fileName); ok {
				return content, nil
			}
		}
	}
	for _, dir := range pluginDirs {
		if content, ok := readPromptFromDir(filepath.Join(dir, "prompts"), fileName); ok {
			return content, nil
		}
	}

	raw, err := assets.FS.ReadFile("prompts/" + fileName)
	if err != nil {
		return "", fmt.Errorf("Prompt %q nicht gefunden: %w", safeName, err)
	}
	return string(raw), nil
}

// Prompt lädt einen Prompt über die aktive Standardkonfiguration.
func Prompt(name string) (string, error) {
	cfg, err := DefaultConfig()
	if err != nil {
		return "", err
	}
	return cfg.Prompt(name)
}
