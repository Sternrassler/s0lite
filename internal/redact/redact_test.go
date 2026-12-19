package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScanRedactsKnownSecretsAndIsIdempotent(t *testing.T) {
	fixtures := []struct {
		name   string
		secret string
		input  string
	}{
		{
			name:   "openai",
			secret: "sk-proj-abc1234567890defghij",
			input:  "key=sk-proj-abc1234567890defghij",
		},
		{
			name:   "anthropic",
			secret: "sk-ant-api03-secretvalue12345",
			input:  "export ANTHROPIC_API_KEY=sk-ant-api03-secretvalue12345",
		},
		{
			name:   "github",
			secret: "ghp_1234567890abcdef1234567890abcdef",
			input:  "token: ghp_1234567890abcdef1234567890abcdef",
		},
		{
			name:   "jwt",
			secret: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdef1234567890",
			input:  "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdef1234567890",
		},
		{
			name:   "pem",
			secret: "MIIEpAIBAAKCAQEAtokenbody",
			input:  "-----BEGIN PRIVATE KEY-----\nMIIEpAIBAAKCAQEAtokenbody\n-----END PRIVATE KEY-----",
		},
		{
			name:   "generic_kv_json",
			secret: "supersecretpass99",
			input:  `{"password":"supersecretpass99","user":"alice"}`,
		},
	}

	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			res := Scan(tc.input)
			if !res.Redacted || res.TotalMatches == 0 {
				t.Fatalf("erwartete Redaktion für %s, bekam %+v", tc.name, res)
			}
			if strings.Contains(res.Text, tc.secret) {
				t.Fatalf("Klartext-Secret nach Redaktion noch enthalten: %q", res.Text)
			}
			if !strings.Contains(res.Text, Placeholder) {
				t.Fatalf("Placeholder %q fehlt in %q", Placeholder, res.Text)
			}
			// Idempotenz: zweiter Durchlauf meldet 0 Treffer.
			res2 := Scan(res.Text)
			if res2.Redacted || res2.Text != res.Text {
				t.Fatalf("Scan ist nicht idempotent: first=%q second=%+v", res.Text, res2)
			}
			if tc.name == "generic_kv_json" {
				var parsed map[string]string
				if err := json.Unmarshal([]byte(res.Text), &parsed); err != nil {
					t.Fatalf("JSON nach Redaktion ungültig (%v): %s", err, res.Text)
				}
				if parsed["password"] != Placeholder || parsed["user"] != "alice" {
					t.Fatalf("JSON-Werte unerwartet: %+v", parsed)
				}
			}
		})
	}
}

func TestScanPreservesBenignTextAndStringsHelper(t *testing.T) {
	benign := "schema: password: string, token: required, count: 42"
	res := Scan(benign)
	if res.Redacted || res.Text != benign {
		t.Fatalf("Harmloser Text wurde fälschlich redigiert: %+v", res)
	}

	items, redacted := Strings([]string{"hello", "api_key=my_secret_value_123"})
	if !redacted {
		t.Fatal("Strings hätte Redaktion melden müssen")
	}
	if items[0] != "hello" || strings.Contains(items[1], "my_secret_value_123") {
		t.Fatalf("Strings Ergebnis unerwartet: %#v", items)
	}
}
