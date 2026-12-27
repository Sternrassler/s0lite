package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

// DefaultOAuthErrorMaxRunes begrenzt die Länge bereinigter OAuth-Fehlermeldungen.
const DefaultOAuthErrorMaxRunes = 300

// EnvTokenSpec beschreibt die .env-/Umgebungs-Schlüssel eines OAuth-Provider-Adapters.
type EnvTokenSpec struct {
	ProviderLabel string
	AccessKey     string
	RefreshKey    string
	ExpiresAtKey  string
}

// EnvTokens hält gelesene OAuth-Tokens eines Providers.
type EnvTokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    string
}

// TokenResponse bildet eine Standard-OAuth-Token-Antwort inklusive Fehlerfeldern ab.
type TokenResponse struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	TokenType    string          `json:"token_type"`
	ExpiresIn    int64           `json:"expires_in"`
	Scope        string          `json:"scope"`
	Error        json.RawMessage `json:"error"`
	ErrorDesc    string          `json:"error_description"`
}

// ReadEnvKey liest einen Konfigurationsschlüssel aus cfg.Env() mit Fallback auf os.Getenv.
func ReadEnvKey(cfg *core.Config, key string) string {
	if cfg != nil {
		if v := strings.TrimSpace(cfg.Env()[key]); v != "" {
			return v
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

// ReadEnvTokens liest Access-, Refresh- und optionales ExpiresAt-Token gemäß spec.
func ReadEnvTokens(cfg *core.Config, spec EnvTokenSpec) EnvTokens {
	var t EnvTokens
	if cfg != nil {
		envMap := cfg.Env()
		if spec.AccessKey != "" {
			t.AccessToken = strings.TrimSpace(envMap[spec.AccessKey])
		}
		if spec.RefreshKey != "" {
			t.RefreshToken = strings.TrimSpace(envMap[spec.RefreshKey])
		}
		if spec.ExpiresAtKey != "" {
			t.ExpiresAt = strings.TrimSpace(envMap[spec.ExpiresAtKey])
		}
	}
	if t.AccessToken == "" && spec.AccessKey != "" {
		t.AccessToken = strings.TrimSpace(os.Getenv(spec.AccessKey))
	}
	if t.RefreshToken == "" && spec.RefreshKey != "" {
		t.RefreshToken = strings.TrimSpace(os.Getenv(spec.RefreshKey))
	}
	if t.ExpiresAt == "" && spec.ExpiresAtKey != "" {
		t.ExpiresAt = strings.TrimSpace(os.Getenv(spec.ExpiresAtKey))
	}
	return t
}

// SaveEnvTokens persistiert nicht-leere OAuth-Tokens in cfg (oder core.DefaultConfig()).
func SaveEnvTokens(cfg *core.Config, spec EnvTokenSpec, accessToken, refreshToken string, expiresAt time.Time) error {
	if cfg == nil {
		var err error
		cfg, err = core.DefaultConfig()
		if err != nil || cfg == nil {
			label := strings.TrimSpace(spec.ProviderLabel)
			if label == "" {
				label = "OAuth"
			}
			return fmt.Errorf("keine Konfiguration zum Speichern der %s-Tokens verfügbar", label)
		}
	}
	if trimmed := strings.TrimSpace(accessToken); trimmed != "" && spec.AccessKey != "" {
		if err := cfg.SetEnv(spec.AccessKey, trimmed); err != nil {
			return err
		}
	}
	if trimmed := strings.TrimSpace(refreshToken); trimmed != "" && spec.RefreshKey != "" {
		if err := cfg.SetEnv(spec.RefreshKey, trimmed); err != nil {
			return err
		}
	}
	if !expiresAt.IsZero() && spec.ExpiresAtKey != "" {
		if err := cfg.SetEnv(spec.ExpiresAtKey, strconv.FormatInt(expiresAt.Unix(), 10)); err != nil {
			return err
		}
	}
	return nil
}

// EffectiveAuthMode ermittelt den konfigurierten Auth-Modus aus Provider-Extras oder cfg.
func EffectiveAuthMode(providerName string, extras map[string]any, cfg *core.Config) string {
	if extras != nil {
		if auth, ok := extras["auth"].(string); ok && strings.TrimSpace(auth) != "" {
			return strings.ToLower(strings.TrimSpace(auth))
		}
	}
	if cfg != nil && strings.TrimSpace(providerName) != "" {
		if v, ok := cfg.Get("providers", providerName, "extras", "auth"); ok {
			if auth, ok := v.(string); ok && strings.TrimSpace(auth) != "" {
				return strings.ToLower(strings.TrimSpace(auth))
			}
		}
	}
	return ""
}

// ParseExpiresAt parst RFC3339(Nano) oder Unix-Sekunden/-Millisekunden.
func ParseExpiresAt(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil && n > 0 {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n), true
		}
		return time.Unix(n, 0), true
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// TokenExpiringSoon prüft, ob expiresAtRaw innerhalb von skew abläuft oder unparsebar ist.
func TokenExpiringSoon(expiresAtRaw string, now time.Time, skew time.Duration) bool {
	exp, ok := ParseExpiresAt(expiresAtRaw)
	if !ok {
		return true
	}
	return exp.Sub(now) < skew
}

// NeedsRefresh prüft, ob ein vorhandenes Refresh-Token für einen Token-Refresh verwendet werden sollte.
func NeedsRefresh(toks EnvTokens, now time.Time, skew time.Duration) bool {
	if toks.RefreshToken == "" {
		return false
	}
	if toks.AccessToken == "" {
		return true
	}
	return TokenExpiringSoon(toks.ExpiresAt, now, skew)
}

// ComputeExpiresAt berechnet den Ablaufzeitpunkt aus expires_in (Sekunden).
func ComputeExpiresAt(now time.Time, expiresIn int64) time.Time {
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return now.UTC().Add(time.Duration(expiresIn) * time.Second)
}

// ParseScopes löst OAuth-Scopes mit Vorrang: expliziter Override -> Umgebung -> Defaults.
func ParseScopes(override []string, cfg *core.Config, envKey string, defaults []string) []string {
	if len(override) > 0 {
		out := make([]string, 0, len(override))
		for _, s := range override {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if envKey != "" {
		if raw := ReadEnvKey(cfg, envKey); raw != "" {
			fields := strings.FieldsFunc(raw, func(r rune) bool {
				return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
			})
			if len(fields) > 0 {
				return fields
			}
		}
	}
	return append([]string(nil), defaults...)
}

// ValidateOAuthTargetURL prüft eine OAuth-Ziel-URL mit allowed und liefert eine bereinigte Sicherheitsmeldung.
func ValidateOAuthTargetURL(u *url.URL, allowed func(*url.URL) bool, providerLabel, allowedHostsDesc string) error {
	if allowed != nil && allowed(u) {
		return nil
	}
	target := "<leer>"
	if u != nil {
		raw := strings.TrimSpace(u.String())
		if u.Scheme != "" || u.Host != "" {
			target = core.SanitizeTerminalText(u.Scheme + "://" + u.Host)
		} else if raw != "" {
			target = core.SanitizeTerminalText(raw)
		}
	}
	return fmt.Errorf("%s-OAuth-Subscription-Token darf aus Sicherheitsgründen nur an HTTPS-Endpoints unter %s gesendet werden (Ziel: %s) – bitte Ziel-URL prüfen oder auf API-Key-Auth wechseln", providerLabel, allowedHostsDesc, target)
}

// TruncateOAuthErrorText bereinigt Terminal-Steuerzeichen und kürzt auf maxRunes.
func TruncateOAuthErrorText(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = DefaultOAuthErrorMaxRunes
	}
	clean := core.SanitizeTerminalText(strings.TrimSpace(raw))
	runes := []rune(clean)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return clean
}

// ExtractOAuthErrorCode extrahiert den Fehlercode/-text aus string- oder objektförmigen JSON-error-Feldern.
func ExtractOAuthErrorCode(rawErr json.RawMessage) string {
	if len(rawErr) == 0 {
		return ""
	}
	var errStr string
	if err := json.Unmarshal(rawErr, &errStr); err == nil && strings.TrimSpace(errStr) != "" {
		return strings.TrimSpace(errStr)
	}
	var errObj struct {
		Message string `json:"message"`
		Code    string `json:"code"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(rawErr, &errObj); err == nil {
		if msg := strings.TrimSpace(errObj.Message); msg != "" {
			return msg
		}
		if code := strings.TrimSpace(errObj.Code); code != "" {
			return code
		}
		if typ := strings.TrimSpace(errObj.Type); typ != "" {
			return typ
		}
	}
	return ""
}

// ParseOAuthErrorMessage extrahiert und bereinigt die beste verfügbare Fehlermeldung aus einer OAuth-Antwort.
func ParseOAuthErrorMessage(rawErr json.RawMessage, errDesc string, raw []byte) string {
	if desc := strings.TrimSpace(errDesc); desc != "" {
		return TruncateOAuthErrorText(desc, DefaultOAuthErrorMaxRunes)
	}
	if code := ExtractOAuthErrorCode(rawErr); code != "" {
		return TruncateOAuthErrorText(code, DefaultOAuthErrorMaxRunes)
	}
	return TruncateOAuthErrorText(string(raw), DefaultOAuthErrorMaxRunes)
}

// ExchangeFormToken sendet einen x-www-form-urlencoded Token-Request und prüft die OAuth-Antwort.
func ExchangeFormToken(ctx context.Context, httpClient *http.Client, endpoint string, form url.Values, errorPrefix string) (TokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return TokenResponse{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return TokenResponse{}, err
	}
	var parsed TokenResponse
	_ = json.Unmarshal(raw, &parsed)

	prefix := strings.TrimSpace(errorPrefix)
	if prefix == "" {
		prefix = "OAuth"
	}
	if resp.StatusCode >= 400 {
		msg := ParseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
		return TokenResponse{}, fmt.Errorf("%s-Token-Fehler (HTTP %d): %s", prefix, resp.StatusCode, msg)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return TokenResponse{}, fmt.Errorf("%s-Antwort enthält kein access_token", prefix)
	}
	return parsed, nil
}

// ParseJWTPayload dekodiert den JSON-Payload-Teil eines JWT-Tokens.
func ParseJWTPayload(token string) (map[string]any, bool) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return nil, false
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadRaw, &claims); err != nil || claims == nil {
		return nil, false
	}
	return claims, true
}

// ParseJWTExp extrahiert den Unix-Sekunden-Ablaufzeitpunkt (exp) aus einem JWT-Token.
func ParseJWTExp(token string) (int64, bool) {
	claims, ok := ParseJWTPayload(token)
	if !ok {
		return 0, false
	}
	return ExtractJWTExp(claims)
}

// ExtractJWTExp liest den positiven exp-Claim als Unix-Sekunden aus einem dekodierten JWT-Payload.
func ExtractJWTExp(claims map[string]any) (int64, bool) {
	if claims == nil {
		return 0, false
	}
	switch v := claims["exp"].(type) {
	case float64:
		if v > 0 {
			return int64(v), true
		}
	case int64:
		if v > 0 {
			return v, true
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}
