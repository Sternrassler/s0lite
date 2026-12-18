package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// RedactedPlaceholder ersetzt erkannte Secrets und Zugangsdaten bei der Sanitisierung.
	RedactedPlaceholder = "[REDACTED]"

	// MaxPreviousRecordBytes begrenzt die zulässige Dateigröße für ein geladenes previousRecord (64 KiB).
	MaxPreviousRecordBytes = 64 * 1024
)

// SanitizeFinding dokumentiert eine ausgelöste Secret-Redaktionsregel ohne Klartext-Leak.
type SanitizeFinding struct {
	Rule  string `json:"rule"`
	Count int    `json:"count"`
}

// SanitizeResult beschreibt das Ergebnis von SanitizeAndScan.
type SanitizeResult struct {
	Text         string            `json:"text"`
	Redacted     bool              `json:"redacted"`
	TotalMatches int               `json:"totalMatches"`
	Findings     []SanitizeFinding `json:"findings,omitempty"`
}

var (
	rePEMPrivateKeyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMPrivateKeyHead  = regexp.MustCompile(`(?m)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:\r?\n[A-Za-z0-9+/=]{16,})+`)
	reAnthropicKey       = regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{8,}`)
	reOpenAIKey          = regexp.MustCompile(`\bsk-(?:proj-|live-|test-|svcacct-)?[A-Za-z0-9_-]{16,}`)
	reGitHubToken        = regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{16,}`)
	reGitHubPAT          = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}`)
	reGoogleAPIKey       = regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}`)
	reAWSAccessKey       = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	reJWT                = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	reAuthHeader         = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*(?:Bearer|Basic)\s+)([^\s"',;\r\n]+)`)
	reStandaloneBearer   = regexp.MustCompile(`(?i)\b(Bearer\s+)([A-Za-z0-9._~+/-]{12,}=*)`)
	reStandaloneBasic    = regexp.MustCompile(`(?i)\b(Basic\s+)([A-Za-z0-9+/]{12,}={0,2})`)
	reGenericSecretKV    = regexp.MustCompile(`(?i)(["']?[A-Za-z0-9_.-]*(?:api[_-]?key|access[_-]?key|secret[_-]?key|private[_-]?key|auth[_-]?key|signing[_-]?key|encryption[_-]?key|master[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|id[_-]?token|session[_-]?token|bearer[_-]?token|client[_-]?secret|webhook[_-]?secret|password|passwd|pwd|token|secret)["']?\s*[:=]\s*)(?:"([^\s"\r\n]{6,})("?)|'([^\s'\r\n]{6,})('?)|\x60([^\s\x60\r\n]{6,})(\x60?)|([^\s"'\x60,;}\r\n]{6,}))`)
)

const minGenericSecretValueLen = 6

func isAlreadyRedactedValue(val string) bool {
	trimmed := strings.TrimSpace(val)
	return trimmed == "" || trimmed == RedactedPlaceholder
}

func isBenignKVValue(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || trimmed == RedactedPlaceholder {
		return true
	}
	switch strings.ToLower(trimmed) {
	case "string", "boolean", "number", "object", "undefined", "required":
		return true
	}
	return false
}

func closerForOpener(open byte) byte {
	switch open {
	case '(':
		return ')'
	case '[':
		return ']'
	default:
		return 0
	}
}

func trimUnquotedTrailingDelimiters(linePrefix, val string) (string, string) {
	var openers []byte
	inQuote := byte(0)
	for i := 0; i < len(linePrefix); i++ {
		c := linePrefix[i]
		if c == '\\' && inQuote != 0 && i+1 < len(linePrefix) {
			i++
			continue
		}
		if c == '"' || c == '\'' {
			if inQuote == 0 {
				inQuote = c
				openers = append(openers, c)
			} else if inQuote == c {
				inQuote = 0
				for len(openers) > 0 {
					top := openers[len(openers)-1]
					openers = openers[:len(openers)-1]
					if top == c {
						break
					}
				}
			}
			continue
		}
		switch c {
		case '(', '[':
			openers = append(openers, c)
		case ')':
			if len(openers) > 0 && openers[len(openers)-1] == '(' {
				openers = openers[:len(openers)-1]
			}
		case ']':
			if len(openers) > 0 && openers[len(openers)-1] == '[' {
				openers = openers[:len(openers)-1]
			}
		}
	}

	trailingOpeners := 0
	for i := len(openers) - 1; i >= 0; i-- {
		if openers[i] != '(' && openers[i] != '[' {
			break
		}
		trailingOpeners++
	}
	if trailingOpeners == 0 || len(val) == 0 {
		return val, ""
	}
	activeOpeners := openers[len(openers)-trailingOpeners:]

	matched := make([]bool, len(val))
	var valOpeners []byte
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '(', '[':
			valOpeners = append(valOpeners, val[i])
		case ')':
			if len(valOpeners) > 0 && valOpeners[len(valOpeners)-1] == '(' {
				valOpeners = valOpeners[:len(valOpeners)-1]
				matched[i] = true
			}
		case ']':
			if len(valOpeners) > 0 && valOpeners[len(valOpeners)-1] == '[' {
				valOpeners = valOpeners[:len(valOpeners)-1]
				matched[i] = true
			}
		}
	}

	maxK := len(activeOpeners)
	if len(val) < maxK {
		maxK = len(val)
	}
	for k := maxK; k >= 1; k-- {
		ok := true
		for j := 0; j < k; j++ {
			idx := len(val) - k + j
			expected := closerForOpener(activeOpeners[len(activeOpeners)-1-j])
			if matched[idx] || val[idx] != expected {
				ok = false
				break
			}
		}
		if ok {
			return val[:len(val)-k], val[len(val)-k:]
		}
	}
	return val, ""
}

func replaceGenericSecretKV(text string) (string, int) {
	matches := reGenericSecretKV.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	count := 0
	for _, m := range matches {
		fullStart, fullEnd := m[0], m[1]
		prefixStart, prefixEnd := m[2], m[3]

		var (
			openQuote  string
			closeQuote string
			val        string
			valStart   int
			unquoted   bool
		)
		switch {
		case m[4] >= 0 && m[5] >= 0:
			openQuote = `"`
			valStart = m[4]
			val = text[m[4]:m[5]]
			if m[6] >= 0 && m[7] >= 0 {
				closeQuote = text[m[6]:m[7]]
			}
		case m[8] >= 0 && m[9] >= 0:
			openQuote = "'"
			valStart = m[8]
			val = text[m[8]:m[9]]
			if m[10] >= 0 && m[11] >= 0 {
				closeQuote = text[m[10]:m[11]]
			}
		case m[12] >= 0 && m[13] >= 0:
			openQuote = "`"
			valStart = m[12]
			val = text[m[12]:m[13]]
			if m[14] >= 0 && m[15] >= 0 {
				closeQuote = text[m[14]:m[15]]
			}
		case m[16] >= 0 && m[17] >= 0:
			unquoted = true
			valStart = m[16]
			val = text[m[16]:m[17]]
		default:
			continue
		}

		suffix := closeQuote
		if unquoted {
			lineStart := strings.LastIndexByte(text[:valStart], '\n') + 1
			val, suffix = trimUnquotedTrailingDelimiters(text[lineStart:valStart], val)
			if len(val) < minGenericSecretValueLen {
				continue
			}
		}
		if isBenignKVValue(val) {
			continue
		}

		b.WriteString(text[last:fullStart])
		b.WriteString(text[prefixStart:prefixEnd])
		b.WriteString(openQuote)
		b.WriteString(RedactedPlaceholder)
		b.WriteString(suffix)
		last = fullEnd
		count++
	}
	if count == 0 {
		return text, 0
	}
	b.WriteString(text[last:])
	return b.String(), count
}

func replacePrefixValue(re *regexp.Regexp, text string, skip func(string) bool) (string, int) {
	matches := re.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, 0
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	count := 0
	for _, m := range matches {
		fullStart, fullEnd := m[0], m[1]
		prefixStart, prefixEnd := m[2], m[3]
		valStart, valEnd := m[4], m[5]
		val := text[valStart:valEnd]
		if skip != nil && skip(val) {
			continue
		}
		b.WriteString(text[last:fullStart])
		b.WriteString(text[prefixStart:prefixEnd])
		b.WriteString(RedactedPlaceholder)
		if len(m) >= 8 && m[6] >= 0 && m[7] >= 0 {
			b.WriteString(text[m[6]:m[7]])
		}
		last = fullEnd
		count++
	}
	if count == 0 {
		return text, 0
	}
	b.WriteString(text[last:])
	return b.String(), count
}

func replaceWholeMatch(re *regexp.Regexp, text string) (string, int) {
	count := 0
	out := re.ReplaceAllStringFunc(text, func(m string) string {
		if m == RedactedPlaceholder {
			return m
		}
		count++
		return RedactedPlaceholder
	})
	return out, count
}

// SanitizeAndScan erkennt und redigiert bekannte Secret-, Token-, Key- und Zugangsdatenmuster
// idempotent und gibt den bereinigten Text samt geheimnisfreiem Befundbericht zurück.
func SanitizeAndScan(input string) SanitizeResult {
	if input == "" {
		return SanitizeResult{}
	}

	cur := input
	var findings []SanitizeFinding
	total := 0

	record := func(rule string, n int) {
		if n <= 0 {
			return
		}
		total += n
		findings = append(findings, SanitizeFinding{
			Rule:  rule,
			Count: n,
		})
	}

	wholeRules := []struct {
		name string
		re   *regexp.Regexp
	}{
		{name: "pem_private_key", re: rePEMPrivateKeyBlock},
		{name: "pem_private_key_partial", re: rePEMPrivateKeyHead},
		{name: "anthropic_key", re: reAnthropicKey},
		{name: "openai_key", re: reOpenAIKey},
		{name: "github_token", re: reGitHubToken},
		{name: "github_pat", re: reGitHubPAT},
		{name: "google_api_key", re: reGoogleAPIKey},
		{name: "aws_access_key", re: reAWSAccessKey},
		{name: "jwt", re: reJWT},
	}
	for _, r := range wholeRules {
		var n int
		cur, n = replaceWholeMatch(r.re, cur)
		record(r.name, n)
	}

	prefixRules := []struct {
		name string
		re   *regexp.Regexp
		skip func(string) bool
	}{
		{name: "authorization_header", re: reAuthHeader, skip: isAlreadyRedactedValue},
		{name: "bearer_token", re: reStandaloneBearer, skip: isAlreadyRedactedValue},
		{name: "basic_auth", re: reStandaloneBasic, skip: isAlreadyRedactedValue},
	}
	for _, r := range prefixRules {
		var n int
		cur, n = replacePrefixValue(r.re, cur, r.skip)
		record(r.name, n)
	}
	var kvMatches int
	cur, kvMatches = replaceGenericSecretKV(cur)
	record("generic_secret_assignment", kvMatches)

	return SanitizeResult{
		Text:         cur,
		Redacted:     total > 0,
		TotalMatches: total,
		Findings:     findings,
	}
}

// SanitizeStrings bereinigt alle Zeichenketten in items mittels SanitizeAndScan.
func SanitizeStrings(items []string) ([]string, bool) {
	if len(items) == 0 {
		return nil, false
	}
	out := make([]string, len(items))
	redacted := false
	for i, s := range items {
		res := SanitizeAndScan(s)
		out[i] = res.Text
		if res.Redacted {
			redacted = true
		}
	}
	return out, redacted
}

// SanitizeHTTPError bildet beliebige Transport-/HTTP-Fehler auf einen geheimnisfreien,
// strukturierten Fehlercode ab (für *llm.HTTPError ausschließlich via SanitizedCode()).
func SanitizeHTTPError(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		code := strings.TrimSpace(httpErr.SanitizedCode())
		if code != "" {
			return code
		}
		return llm.SanitizedHTTPErrorCode(httpErr.StatusCode)
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "timeout"
		}
		return "network_error"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, llm.ErrUnavailable) {
		return "network_error"
	}
	if errors.Is(err, ErrDisallowedTool) {
		return "disallowed_tool"
	}
	return "error"
}

// sanitizeRecordCopy erstellt eine bereinigte Kopie von rec ohne Klartext-Secrets.
func sanitizeRecordCopy(rec *ReviewRecord) (*ReviewRecord, bool) {
	if rec == nil {
		return nil, false
	}
	cp := rec.Clone()
	redacted := false

	apply := func(s *string) {
		if s == nil || *s == "" {
			return
		}
		res := SanitizeAndScan(*s)
		*s = res.Text
		if res.Redacted {
			redacted = true
		}
	}

	apply(&cp.Objective)
	if len(cp.SuccessCriteria) > 0 {
		san, r := SanitizeStrings(cp.SuccessCriteria)
		cp.SuccessCriteria = san
		redacted = redacted || r
	}
	if len(cp.Gaps) > 0 {
		san, r := SanitizeStrings(cp.Gaps)
		cp.Gaps = san
		redacted = redacted || r
	}
	if len(cp.CoverageDeficitReasons) > 0 {
		san, r := SanitizeStrings(cp.CoverageDeficitReasons)
		cp.CoverageDeficitReasons = san
		redacted = redacted || r
	}
	if cp.SelfCheck != nil {
		apply(&cp.SelfCheck.Command)
	}
	if cp.UserApproval != nil {
		apply(&cp.UserApproval.ApprovedBy)
		apply(&cp.UserApproval.OverrideReason)
	}
	for i := range cp.Reviewers {
		apply(&cp.Reviewers[i].Summary)
		apply(&cp.Reviewers[i].ReportMarkdown)
		apply(&cp.Reviewers[i].RawResponse)
		if len(cp.Reviewers[i].Gaps) > 0 {
			san, r := SanitizeStrings(cp.Reviewers[i].Gaps)
			cp.Reviewers[i].Gaps = san
			redacted = redacted || r
		}
		if len(cp.Reviewers[i].CoverageDeficitReasons) > 0 {
			san, r := SanitizeStrings(cp.Reviewers[i].CoverageDeficitReasons)
			cp.Reviewers[i].CoverageDeficitReasons = san
			redacted = redacted || r
		}
		for j := range cp.Reviewers[i].Findings {
			apply(&cp.Reviewers[i].Findings[j].Title)
			apply(&cp.Reviewers[i].Findings[j].Detail)
		}
	}
	for i := range cp.CandidatesTried {
		apply(&cp.CandidatesTried[i].Reason)
	}
	return &cp, redacted
}

// resolveRecordBaseDir liefert das zulässige Basisverzeichnis für Review-Nachweise.
func resolveRecordBaseDir(cfg Config, repoRoot string) (string, error) {
	dirKind, ok := parseRecordDir(cfg.RecordDir)
	if !ok {
		return "", fmt.Errorf("review.recordDir: ungültiger Wert %q (erlaubt: home, repo)", cfg.RecordDir)
	}
	switch dirKind {
	case RecordDirHome:
		return filepath.Clean(filepath.Join(core.Home(), "reviews")), nil
	case RecordDirRepo:
		if strings.TrimSpace(repoRoot) == "" {
			return "", errors.New("repoRoot darf bei recordDir=repo nicht leer sein")
		}
		return filepath.Clean(filepath.Join(filepath.Clean(repoRoot), "docs", "reviews")), nil
	default:
		return "", fmt.Errorf("review.recordDir: ungültiger Wert %q", cfg.RecordDir)
	}
}

// ensureNoSymlinkWithinBase prüft, dass target innerhalb von baseDir liegt und weder baseDir
// noch irgendein Pfadbestandteil darunter ein Symlink ist.
func ensureNoSymlinkWithinBase(baseDir, target string) error {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return fmt.Errorf("Pfadprüfung fehlgeschlagen: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("Pfad %q verlässt Basisverzeichnis %q", target, baseDir)
	}

	if info, err := os.Lstat(cleanBase); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Basisverzeichnis %q darf kein Symlink sein", cleanBase)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if rel == "." {
		return nil
	}

	cur := cleanBase
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return fmt.Errorf("Pfad-Traversal in %q unzulässig", target)
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Symlink im Pfad %q unzulässig", cur)
		}
	}
	return nil
}

// readRegularFileBounded liest eine reguläre Datei ohne Symlink-Verfolgung und mit striktem Größenlimit.
func readRegularFileBounded(fullPath string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(fullPath)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("Symlink %q ist unzulässig", fullPath)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("Datei %q ist keine reguläre Datei", fullPath)
	}
	if maxBytes > 0 && linfo.Size() > maxBytes {
		return nil, fmt.Errorf("Datei %q überschreitet Größenlimit von %d Bytes (%d Bytes)", fullPath, maxBytes, linfo.Size())
	}

	f, err := os.OpenFile(fullPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("Symlink %q ist unzulässig", fullPath)
		}
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		return nil, fmt.Errorf("Datei %q ist keine reguläre Datei oder wurde ersetzt", fullPath)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("Datei %q überschreitet Größenlimit von %d Bytes (%d Bytes)", fullPath, maxBytes, info.Size())
	}

	var r io.Reader = f
	if maxBytes > 0 {
		r = io.LimitReader(f, maxBytes+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("Datei %q überschreitet Größenlimit von %d Bytes", fullPath, maxBytes)
	}
	return data, nil
}

// LoadPreviousRecord lädt ein vorheriges Review-Record ausschließlich dann, wenn
// previousRunId, repoId und taskId zum aufgelösten Nachweispfad (Config.ResolveRunDir) passen,
// alle Pfadbestandteile frei von Symlinks/Traversal sind, record.json regulär und <= 64 KiB ist
// und der kanonische recordSha256-Digest verifiziert wurde. Der zurückgegebene Record ist
// per SanitizeAndScan bereinigt.
func LoadPreviousRecord(cfg Config, repoRoot, repoID, taskID, previousRunID string) (*ReviewRecord, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := ValidatePathSegment("repo-id", repoID); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	if err := ValidatePathSegment("task-id", taskID); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	if err := ValidatePathSegment("runId", previousRunID); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}

	baseDir, err := resolveRecordBaseDir(cfg, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	runDir, err := cfg.ResolveRunDir(repoRoot, repoID, taskID, previousRunID)
	if err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	if err := ensureNoSymlinkWithinBase(baseDir, runDir); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	runInfo, err := os.Lstat(runDir)
	if err != nil {
		return nil, fmt.Errorf("previousRecord-Verzeichnis %q nicht lesbar: %w", runDir, err)
	}
	if runInfo.Mode()&os.ModeSymlink != 0 || !runInfo.IsDir() {
		return nil, fmt.Errorf("previousRecord-Verzeichnis %q ist kein reguläres Verzeichnis", runDir)
	}

	recordPath := filepath.Join(runDir, RecordFileName)
	if err := ensureNoSymlinkWithinBase(baseDir, recordPath); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}

	raw, err := readRegularFileBounded(recordPath, MaxPreviousRecordBytes)
	if err != nil {
		return nil, fmt.Errorf("previousRecord lesen fehlgeschlagen: %w", err)
	}

	var rec ReviewRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("previousRecord JSON ungültig: %w", err)
	}

	if rec.RunID != previousRunID {
		return nil, fmt.Errorf("previousRecord: runId %q passt nicht zu erwarteter previousRunId %q", rec.RunID, previousRunID)
	}
	if rec.RepoID != repoID {
		return nil, fmt.Errorf("previousRecord: repoId %q passt nicht zu erwartetem Repo %q", rec.RepoID, repoID)
	}
	if rec.TaskID != taskID {
		return nil, fmt.Errorf("previousRecord: taskId %q passt nicht zu erwarteter taskId %q", rec.TaskID, taskID)
	}
	if err := VerifyRecordDigest(&rec); err != nil {
		return nil, fmt.Errorf("previousRecord: Integritätsprüfung fehlgeschlagen: %w", err)
	}

	sanitized, _ := sanitizeRecordCopy(&rec)
	return sanitized, nil
}

// FormatPreviousRecordForPrompt serialisiert ein geladenes previousRecord kompakt und
// garantiert secret-bereinigt für den externen Reviewer-Handoff.
func FormatPreviousRecordForPrompt(rec *ReviewRecord) (string, SanitizeResult, error) {
	if rec == nil {
		return "", SanitizeResult{}, nil
	}
	sanitized, _ := sanitizeRecordCopy(rec)
	summary := struct {
		RunID           string           `json:"runId"`
		RepoID          string           `json:"repoId"`
		TaskID          string           `json:"taskId"`
		Round           int              `json:"round"`
		Stage           Stage            `json:"stage"`
		Verdict         string           `json:"verdict"`
		RecordSHA256    string           `json:"recordSha256"`
		ReviewedHead    string           `json:"reviewedHead,omitempty"`
		Objective       string           `json:"objective,omitempty"`
		SuccessCriteria []string         `json:"successCriteria,omitempty"`
		Gaps            []string         `json:"gaps,omitempty"`
		CoverageDeficit bool             `json:"coverageDeficit"`
		Reviewers       []ReviewerResult `json:"reviewers,omitempty"`
	}{
		RunID:           sanitized.RunID,
		RepoID:          sanitized.RepoID,
		TaskID:          sanitized.TaskID,
		Round:           sanitized.Round,
		Stage:           sanitized.Stage,
		Verdict:         sanitized.Verdict,
		RecordSHA256:    sanitized.RecordSHA256,
		ReviewedHead:    sanitized.ReviewedHead,
		Objective:       sanitized.Objective,
		SuccessCriteria: slices.Clone(sanitized.SuccessCriteria),
		Gaps:            slices.Clone(sanitized.Gaps),
		CoverageDeficit: sanitized.CoverageDeficit,
		Reviewers:       sanitized.Reviewers,
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return "", SanitizeResult{}, err
	}
	res := SanitizeAndScan(string(raw))
	return res.Text, res, nil
}
