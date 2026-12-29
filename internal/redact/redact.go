package redact

import (
	"regexp"
	"slices"
	"strings"
)

// Placeholder ersetzt erkannte Secrets und Zugangsdaten bei der Sanitisierung.
const Placeholder = "[REDACTED]"

// Finding dokumentiert eine ausgelöste Secret-Redaktionsregel ohne Klartext-Leak.
type Finding struct {
	Rule  string `json:"rule"`
	Count int    `json:"count"`
}

// Result beschreibt das Ergebnis von Scan.
type Result struct {
	Text         string    `json:"text"`
	Redacted     bool      `json:"redacted"`
	TotalMatches int       `json:"totalMatches"`
	Findings     []Finding `json:"findings,omitempty"`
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
	return trimmed == "" || trimmed == Placeholder
}

func isBenignKVValue(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || trimmed == Placeholder {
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

func scanPrefixOpeners(linePrefix string) []byte {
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
	return openers
}

func markMatchedValueClosers(val string) []bool {
	matched := make([]bool, len(val))
	var valOpeners []byte
	for i := range len(val) {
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
	return matched
}

func trimUnquotedTrailingDelimiters(linePrefix, val string) (string, string) {
	openers := scanPrefixOpeners(linePrefix)
	trailingOpeners := 0
	for _, opener := range slices.Backward(openers) {
		if opener != '(' && opener != '[' {
			break
		}
		trailingOpeners++
	}
	if trailingOpeners == 0 || len(val) == 0 {
		return val, ""
	}
	activeOpeners := openers[len(openers)-trailingOpeners:]
	matched := markMatchedValueClosers(val)

	maxK := min(len(val), len(activeOpeners))
	for k := maxK; k >= 1; k-- {
		ok := true
		for j := range k {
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
		matchedQuote := false
		for _, q := range []struct {
			quote string
			base  int
		}{
			{`"`, 4},
			{"'", 8},
			{"`", 12},
		} {
			if m[q.base] >= 0 && m[q.base+1] >= 0 {
				openQuote = q.quote
				valStart = m[q.base]
				val = text[m[q.base]:m[q.base+1]]
				if m[q.base+2] >= 0 && m[q.base+3] >= 0 {
					closeQuote = text[m[q.base+2]:m[q.base+3]]
				}
				matchedQuote = true
				break
			}
		}
		if !matchedQuote {
			if m[16] >= 0 && m[17] >= 0 {
				unquoted = true
				valStart = m[16]
				val = text[m[16]:m[17]]
			} else {
				continue
			}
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
		b.WriteString(Placeholder)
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
		b.WriteString(Placeholder)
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
		if m == Placeholder {
			return m
		}
		count++
		return Placeholder
	})
	return out, count
}

// Scan erkennt und redigiert bekannte Secret-, Token-, Key- und Zugangsdatenmuster
// idempotent und gibt den bereinigten Text samt geheimnisfreiem Befundbericht zurück.
func Scan(input string) Result {
	if input == "" {
		return Result{}
	}

	cur := input
	var findings []Finding
	total := 0

	record := func(rule string, n int) {
		if n <= 0 {
			return
		}
		total += n
		findings = append(findings, Finding{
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

	return Result{
		Text:         cur,
		Redacted:     total > 0,
		TotalMatches: total,
		Findings:     findings,
	}
}

// Text gibt die redigierte Fassung von input zurück.
func Text(input string) string {
	return Scan(input).Text
}

// Strings bereinigt alle Zeichenketten in items mittels Scan.
func Strings(items []string) ([]string, bool) {
	if len(items) == 0 {
		return nil, false
	}
	out := make([]string, len(items))
	redacted := false
	for i, s := range items {
		res := Scan(s)
		out[i] = res.Text
		if res.Redacted {
			redacted = true
		}
	}
	return out, redacted
}
