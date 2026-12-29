package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/redact"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestSanitizeAndScanRedactsAllKnownSecretPatterns(t *testing.T) {
	secrets := []string{
		"sk-ant-api03-SynthTestKey9876543210abcdef",
		"sk-proj-SynthOpenAIKey1234567890abcdef",
		"ghp_1234567890abcdef1234567890abcdef1234",
		"github_pat_11ABCDEF0123456789_syntheticSecretValue99",
		"AIzaSySyntheticGoogleApiKey1234567890abcd",
		"AKIAIOSFODNN7EXAMPLE",
		"ASIAIOSFODNN7EXAMPLE",
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ0ZXN0LXVzZXIifQ.c3ludGhldGljU2lnbmF0dXJlMTIz",
		"superSecretBearerTok12345",
		"dXNlcjpzdXBlclNlY3JldFBhc3M=",
		"MySuperSecretPass42!",
		"tok_live_synthetic_99887766",
		"MIIEpAIBAAKCAQEAsyntheticPemBodyLine1234567890",
	}

	input := strings.Join([]string{
		"diff --git a/cfg.go b/cfg.go",
		"+const anth = \"" + secrets[0] + "\"",
		"+const oai = \"" + secrets[1] + "\"",
		"+const gh = \"" + secrets[2] + "\"",
		"+const ghp = \"" + secrets[3] + "\"",
		"+const goog = \"" + secrets[4] + "\"",
		"+const aws1 = \"" + secrets[5] + "\"",
		"+const aws2 = \"" + secrets[6] + "\"",
		"+const jwt = \"" + secrets[7] + "\"",
		"Authorization: Bearer " + secrets[8],
		"Authorization: Basic " + secrets[9],
		"db_password = \"" + secrets[10] + "\"",
		"\"api_token\": \"" + secrets[11] + "\"",
		"-----BEGIN RSA PRIVATE KEY-----\n" + secrets[12] + "\n-----END RSA PRIVATE KEY-----",
	}, "\n")

	res := redact.Scan(input)
	if !res.Redacted {
		t.Fatal("SanitizeAndScan hätte Secrets redigieren müssen")
	}
	if res.TotalMatches < 10 || len(res.Findings) == 0 {
		t.Fatalf("erwartete Befunde, bekam total=%d findings=%+v", res.TotalMatches, res.Findings)
	}
	for i, secret := range secrets {
		if strings.Contains(res.Text, secret) {
			t.Fatalf("Secret[%d] (%q) wurde nicht redigiert:\n%s", i, secret, res.Text)
		}
	}
	if !strings.Contains(res.Text, RedactedPlaceholder) {
		t.Fatalf("Platzhalter %q fehlt im bereinigten Text", RedactedPlaceholder)
	}

	// Idempotenz: Zweiter Durchlauf darf keine neuen Treffer melden.
	res2 := redact.Scan(res.Text)
	if res2.Redacted || res2.Text != res.Text {
		t.Fatalf("SanitizeAndScan ist nicht idempotent: redacted=%v diff=%q", res2.Redacted, res2.Text)
	}
}

func TestSanitizeAndScanIdempotentForKVAndBracketedValues(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		want   string
		forbid []string
	}{
		{
			name:  "kv-with-openai-key",
			input: `api_key = "sk-proj-SynthOpenAIKey1234567890abcdef"`,
			want:  `api_key = "[REDACTED]"`,
		},
		{
			name:   "kv-with-prefixed-key",
			input:  `api_key = "prefix-sk-proj-SynthOpenAIKey1234567890abcdef"`,
			want:   `api_key = "[REDACTED]"`,
			forbid: []string{"prefix", "SynthOpenAIKey"},
		},
		{
			name:   "kv-aws-composite-quoted-slash",
			input:  `aws_secret = "AKIAIOSFODNN7EXAMPLE/wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"`,
			want:   `aws_secret = "[REDACTED]"`,
			forbid: []string{"AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI", "EXAMPLEKEY"},
		},
		{
			name:   "kv-aws-composite-unquoted-colon",
			input:  `secret=AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY`,
			want:   `secret=[REDACTED]`,
			forbid: []string{"AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY"},
		},
		{
			name:   "kv-anthropic-with-trailing-rest",
			input:  `token=sk-ant-xxxxxxxx.rest`,
			want:   `token=[REDACTED]`,
			forbid: []string{"sk-ant-xxxxxxxx", ".rest"},
		},
		{
			name:   "kv-password-prefix-before-github-token",
			input:  `password=Pass!ghp_1234567890abcdef1234567890abcdef1234`,
			want:   `password=[REDACTED]`,
			forbid: []string{"Pass!", "ghp_1234567890abcdef"},
		},
		{
			name:   "kv-password-prefix-before-anthropic-key",
			input:  `password = "hunter2-sk-ant-xxxxxxxx"`,
			want:   `password = "[REDACTED]"`,
			forbid: []string{"hunter2", "sk-ant-xxxxxxxx"},
		},
		{
			name:   "kv-redacted-prefix-with-trailing-secret",
			input:  `password=[REDACTED]abc123secret`,
			want:   `password=[REDACTED]`,
			forbid: []string{"abc123secret"},
		},
		{
			name:   "kv-redacted-colon-secret",
			input:  `secret=[REDACTED]:secret`,
			want:   `secret=[REDACTED]`,
			forbid: []string{":secret"},
		},
		{
			name:   "kv-quoted-password-with-brackets-and-parens",
			input:  `password = "abc]def)123"`,
			want:   `password = "[REDACTED]"`,
			forbid: []string{"abc", "def", "123"},
		},
		{
			name:   "kv-unquoted-password-with-brackets-and-parens",
			input:  `password=abc]def)123`,
			want:   `password=[REDACTED]`,
			forbid: []string{"abc", "def", "123"},
		},
		{
			name:   "kv-unquoted-password-ending-with-bracket",
			input:  `password=abc123]`,
			want:   `password=[REDACTED]`,
			forbid: []string{"abc123"},
		},
		{
			name:  "bracketed-unquoted-token",
			input: `[token=mysecretvalue123]`,
			want:  `[token=[REDACTED]]`,
		},
		{
			name:  "parenthesized-unquoted-password",
			input: `(password=mysecretvalue123)`,
			want:  `(password=[REDACTED])`,
		},
		{
			name:  "json-kv-password",
			input: `{"db_password": "MySuperSecretPass42!"}`,
			want:  `{"db_password": "[REDACTED]"}`,
		},
		{
			name:   "auth-header-composite-bearer",
			input:  `Authorization: Bearer sk-ant-xxxxxxxx:extraSecret`,
			want:   `Authorization: Bearer [REDACTED]`,
			forbid: []string{"sk-ant-xxxxxxxx", "extraSecret"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res1 := redact.Scan(tc.input)
			if !res1.Redacted {
				t.Fatalf("erwartete Redaktion für %q", tc.input)
			}
			if res1.Text != tc.want {
				t.Fatalf("redact.Scan(%q) = %q, erwartet %q", tc.input, res1.Text, tc.want)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(res1.Text, bad) {
					t.Fatalf("redact.Scan(%q) leakt Secret-Rest %q in %q", tc.input, bad, res1.Text)
				}
			}
			res2 := redact.Scan(res1.Text)
			if res2.Redacted || res2.Text != res1.Text {
				t.Fatalf("SanitizeAndScan ist nicht idempotent für %q: redacted=%v text=%q", tc.name, res2.Redacted, res2.Text)
			}
		})
	}
}

func TestSanitizeAndScanCoversStructuredInputsAndPreviousRecordPrompt(t *testing.T) {
	secretObj := "sk-proj-ObjectiveSecret1234567890abcd"
	secretCrit := "ghp_CriteriaSecret1234567890abcdef1234"
	secretResp := "AIzaSyReviewerResponseSecret1234567890ab"
	secretPrev := "AKIA1234567890ABCDEF"

	objRes := redact.Scan("Implementiere Login mit " + secretObj)
	if strings.Contains(objRes.Text, secretObj) || !objRes.Redacted {
		t.Fatalf("objective nicht bereinigt: %+v", objRes)
	}

	sanCrit, critRedacted := redact.Strings([]string{"Prüfe Token " + secretCrit})
	if !critRedacted || strings.Contains(sanCrit[0], secretCrit) {
		t.Fatalf("success_criteria nicht bereinigt: %v", sanCrit)
	}

	parsed, err := parseReviewerOutput(fmt.Sprintf(`{"verdict":"offen","summary":"Leaked %s","gaps":["Entferne %s"]}`, secretResp, secretObj))
	if err != nil {
		t.Fatalf("ParseReviewerOutput unerwarteter Fehler: %v", err)
	}
	if strings.Contains(parsed.Summary, secretResp) || strings.Contains(parsed.Gaps[0], secretObj) {
		t.Fatalf("Reviewer-Antwort nicht bereinigt: %+v", parsed)
	}

	prev := &ReviewRecord{
		RunID:           "20261218T060000Z-a1b2c3d4e5f60708",
		RepoID:          "repo-1",
		TaskID:          "task-1",
		Round:           1,
		Stage:           cascade.Stage2,
		Verdict:         cascade.VerdictOffen,
		Objective:       "Key " + secretPrev,
		SuccessCriteria: []string{"No " + secretCrit},
		Gaps:            []string{"Gap " + secretObj},
	}
	promptText, _, err := formatPreviousRecordForPrompt(prev)
	if err != nil {
		t.Fatalf("FormatPreviousRecordForPrompt fehlgeschlagen: %v", err)
	}
	for _, s := range []string{secretPrev, secretCrit, secretObj} {
		if strings.Contains(promptText, s) {
			t.Fatalf("previousRecord-Prompt leakt Secret %q: %s", s, promptText)
		}
	}
}

func TestLoadPreviousRecordValidationAndTamperChecks(t *testing.T) {
	base := t.TempDir()
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	cfg := cascade.DefaultConfig()
	cfg.RecordDir = cascade.RecordDirHome

	pub, err := PublishRun(PublishRunInput{
		Config: cfg,
		Record: ReviewRecord{
			RunID:           "20261218T061000Z-1122334455667788",
			RepoID:          "repo-alpha",
			TaskID:          "task-46",
			Round:           1,
			SnapshotMode:    gitscope.SnapshotModeCommit,
			Stage:           cascade.Stage2,
			Verdict:         cascade.VerdictOffen,
			Objective:       "Prüfe Auth-Layer",
			SuccessCriteria: []string{"Keine Leaks"},
			Gaps:            []string{"Tests ergänzen"},
		},
		DiffPatch:      "diff --git a/a.go b/a.go\n",
		ReviewMarkdown: "# Bericht\n",
		Now:            time.Date(2026, 12, 18, 6, 10, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PublishRun fehlgeschlagen: %v", err)
	}

	// 1. Erfolgreiches Laden bei passender repoId + taskId + previousRunId + verifiziertem recordSha256.
	loaded, err := LoadPreviousRecord(cfg, "", "repo-alpha", "task-46", pub.Record.RunID)
	if err != nil {
		t.Fatalf("LoadPreviousRecord unerwarteter Fehler: %v", err)
	}
	if loaded.RunID != pub.Record.RunID || loaded.RecordSHA256 != pub.Record.RecordSHA256 {
		t.Fatalf("unerwarteter geladener Record: %+v", loaded)
	}

	// 2. Abbruch bei repoId-Mismatch (Record unter falschem Repo abgelegt).
	wrongRepoDir, err := cfg.ResolveRunDir("", "repo-beta", "task-46", pub.Record.RunID)
	if err != nil {
		t.Fatalf("ResolveRunDir: %v", err)
	}
	if err := os.MkdirAll(wrongRepoDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	rawOrig, err := os.ReadFile(pub.RecordPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wrongRepoDir, RecordFileName), rawOrig, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := LoadPreviousRecord(cfg, "", "repo-beta", "task-46", pub.Record.RunID); err == nil {
		t.Fatal("LoadPreviousRecord hätte bei repoId-Mismatch fehlschlagen müssen")
	}

	// 3. Abbruch bei taskId-Mismatch.
	wrongTaskDir, err := cfg.ResolveRunDir("", "repo-alpha", "task-99", pub.Record.RunID)
	if err != nil {
		t.Fatalf("ResolveRunDir: %v", err)
	}
	if err := os.MkdirAll(wrongTaskDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wrongTaskDir, RecordFileName), rawOrig, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := LoadPreviousRecord(cfg, "", "repo-alpha", "task-99", pub.Record.RunID); err == nil {
		t.Fatal("LoadPreviousRecord hätte bei taskId-Mismatch fehlschlagen müssen")
	}

	// 4. Abbruch bei Path-Traversal in Parametern.
	if _, err := LoadPreviousRecord(cfg, "", "repo-alpha", "../escape", pub.Record.RunID); err == nil {
		t.Fatal("LoadPreviousRecord hätte bei taskId-Traversal fehlschlagen müssen")
	}
	if _, err := LoadPreviousRecord(cfg, "", "repo-alpha", "task-46", "../escape"); err == nil {
		t.Fatal("LoadPreviousRecord hätte bei runId-Traversal fehlschlagen müssen")
	}

	// 5. Abbruch bei Manipulation (recordSha256 stimmt nicht mehr).
	tamperedRunID := "20261218T061001Z-aaaaaaaaaaaaaaaa"
	tampered := pub.Record.Clone()
	tampered.RunID = tamperedRunID
	tampered.Verdict = cascade.VerdictErfuellt
	tamperedBytes, err := json.Marshal(tampered)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	tamperedDir, err := cfg.ResolveRunDir("", "repo-alpha", "task-46", tamperedRunID)
	if err != nil {
		t.Fatalf("ResolveRunDir: %v", err)
	}
	if err := os.MkdirAll(tamperedDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tamperedDir, RecordFileName), tamperedBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := LoadPreviousRecord(cfg, "", "repo-alpha", "task-46", tamperedRunID); err == nil {
		t.Fatal("LoadPreviousRecord hätte bei manipuliertem recordSha256 fehlschlagen müssen")
	}

	// 6. Abbruch bei Dateigröße > 64 KiB.
	hugeRunID := "20261218T061002Z-bbbbbbbbbbbbbbbb"
	hugeRec := pub.Record.Clone()
	hugeRec.RunID = hugeRunID
	hugeRec.Objective = strings.Repeat("x", MaxPreviousRecordBytes+1024)
	hugeRec.RecordSHA256, err = computeRecordSHA256(&hugeRec)
	if err != nil {
		t.Fatalf("ComputeRecordSHA256: %v", err)
	}
	hugeDir, err := cfg.ResolveRunDir("", "repo-alpha", "task-46", hugeRunID)
	if err != nil {
		t.Fatalf("ResolveRunDir: %v", err)
	}
	if err := os.MkdirAll(hugeDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	hugeBytes, _ := json.Marshal(hugeRec)
	if err := os.WriteFile(filepath.Join(hugeDir, RecordFileName), hugeBytes, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := LoadPreviousRecord(cfg, "", "repo-alpha", "task-46", hugeRunID); err == nil {
		t.Fatal("LoadPreviousRecord hätte bei Datei > 64 KiB fehlschlagen müssen")
	}

	// 7. Abbruch bei Symlink auf record.json.
	symRunID := "20261218T061003Z-cccccccccccccccc"
	symDir, err := cfg.ResolveRunDir("", "repo-alpha", "task-46", symRunID)
	if err != nil {
		t.Fatalf("ResolveRunDir: %v", err)
	}
	if err := os.MkdirAll(symDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Symlink(pub.RecordPath, filepath.Join(symDir, RecordFileName)); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := LoadPreviousRecord(cfg, "", "repo-alpha", "task-46", symRunID); err == nil {
		t.Fatal("LoadPreviousRecord hätte bei Symlink auf record.json fehlschlagen müssen")
	}
}

func TestSanitizeHTTPErrorReturnsStructuredCodesWithoutRawBody(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "http-429",
			err:  &llm.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "Authorization: Bearer sk-secret-1234567890abcdef"},
			want: "http_429",
		},
		{
			name: "http-401",
			err:  &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: "invalid key sk-ant-secret12345678"},
			want: "http_401",
		},
		{
			name: "http-408-timeout",
			err:  &llm.HTTPError{StatusCode: http.StatusRequestTimeout, Body: "gateway timeout"},
			want: "timeout",
		},
		{
			name: "http-503",
			err:  &llm.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "upstream error"},
			want: "http_5xx",
		},
		{
			name: "wrapped-http-error",
			err:  fmt.Errorf("call failed: %w", &llm.HTTPError{StatusCode: http.StatusForbidden, Body: "forbidden secret"}),
			want: "http_403",
		},
		{
			name: "context-deadline",
			err:  context.DeadlineExceeded,
			want: "timeout",
		},
		{
			name: "context-canceled",
			err:  context.Canceled,
			want: "canceled",
		},
		{
			name: "unavailable",
			err:  fmt.Errorf("net: %w", llm.ErrUnavailable),
			want: "network_error",
		},
		{
			name: "generic",
			err:  errors.New("plain error with sk-proj-1234567890abcdef"),
			want: "error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeHTTPError(tc.err)
			if got != tc.want {
				t.Fatalf("SanitizeHTTPError(%s) = %q, erwartet %q", tc.name, got, tc.want)
			}
			if strings.Contains(got, "sk-") || strings.Contains(got, "secret") {
				t.Fatalf("Fehlercode %q darf keinen Roh-Body/Secret enthalten", got)
			}
		})
	}
}
