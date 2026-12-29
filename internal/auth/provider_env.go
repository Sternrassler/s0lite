package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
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

// parseExpiresAt parst RFC3339(Nano) oder Unix-Sekunden/-Millisekunden.
func parseExpiresAt(raw string) (time.Time, bool) {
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
	exp, ok := parseExpiresAt(expiresAtRaw)
	if !ok {
		return true
	}
	return exp.Sub(now) < skew
}

// needsRefresh prüft, ob ein vorhandenes Refresh-Token für einen Token-Refresh verwendet werden sollte.
func needsRefresh(toks EnvTokens, now time.Time, skew time.Duration) bool {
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
// ValidateOAuthProviderURL prüft, dass eine konfigurierte Provider-Basis-URL für OAuth
// nicht leer ist, einen Host besitzt und http oder https als Schema nutzt.
func ValidateOAuthProviderURL(rawURL, providerLabel string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%s-Provider-URL darf nicht leer sein", providerLabel)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || strings.TrimSpace(u.Host) == "" {
		return fmt.Errorf("ungültige %s-OAuth-Ziel-URL", providerLabel)
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return fmt.Errorf("ungültiges Schema für %s-OAuth-Ziel-URL", providerLabel)
	}
	return nil
}

func ValidateOAuthTargetURL(u *url.URL, allowed func(*url.URL) bool, providerLabel, allowedHostsDesc string) error {
	if allowed != nil && allowed(u) {
		return nil
	}
	target := "<leer>"
	if u != nil {
		raw := strings.TrimSpace(u.String())
		if u.Scheme != "" || u.Host != "" {
			target = termtext.SanitizeTerminalText(u.Scheme + "://" + u.Host)
		} else if raw != "" {
			target = termtext.SanitizeTerminalText(raw)
		}
	}
	return fmt.Errorf("%s-OAuth-Subscription-Token darf aus Sicherheitsgründen nur an HTTPS-Endpoints unter %s gesendet werden (Ziel: %s) – bitte Ziel-URL prüfen oder auf API-Key-Auth wechseln", providerLabel, allowedHostsDesc, target)
}

// truncateOAuthErrorText bereinigt Terminal-Steuerzeichen und kürzt auf maxRunes.
func truncateOAuthErrorText(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = DefaultOAuthErrorMaxRunes
	}
	clean := termtext.SanitizeTerminalText(strings.TrimSpace(raw))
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
		return truncateOAuthErrorText(desc, DefaultOAuthErrorMaxRunes)
	}
	if code := ExtractOAuthErrorCode(rawErr); code != "" {
		return truncateOAuthErrorText(code, DefaultOAuthErrorMaxRunes)
	}
	return truncateOAuthErrorText(string(raw), DefaultOAuthErrorMaxRunes)
}

func buildRefreshTokenForm(clientID, clientSecret, refreshToken string) url.Values {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	if strings.TrimSpace(clientSecret) != "" {
		form.Set("client_secret", clientSecret)
	}
	return form
}

// ExchangeRefreshTokenForm sendet einen x-www-form-urlencoded refresh_token-Request und prüft die OAuth-Antwort.
func ExchangeRefreshTokenForm(
	ctx context.Context,
	httpClient *http.Client,
	endpoint, clientID, clientSecret, refreshToken, errorPrefix string,
) (TokenResponse, error) {
	return ExchangeFormToken(ctx, httpClient, endpoint, buildRefreshTokenForm(clientID, clientSecret, refreshToken), errorPrefix)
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
	defer func() { _ = resp.Body.Close() }()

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

// parseJWTExp extrahiert den Unix-Sekunden-Ablaufzeitpunkt (exp) aus einem JWT-Token.
func parseJWTExp(token string) (int64, bool) {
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

// ConfigCache speichert thread-sicher die zuletzt beobachtete Konfiguration eines Provider-Plugins.
type ConfigCache struct {
	mu       sync.RWMutex
	observed *core.Config
}

// Remember merkt sich eine nicht-leere Konfiguration.
func (c *ConfigCache) Remember(cfg *core.Config) {
	if c == nil || cfg == nil {
		return
	}
	c.mu.Lock()
	c.observed = cfg
	c.mu.Unlock()
}

// Resolve liefert explicit, sonst die zuletzt beobachtete Konfiguration, sonst DefaultConfig.
func (c *ConfigCache) Resolve(explicit *core.Config) *core.Config {
	if explicit != nil {
		return explicit
	}
	if c != nil {
		c.mu.RLock()
		cfg := c.observed
		c.mu.RUnlock()
		if cfg != nil {
			return cfg
		}
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

// ResolveWithFallback liefert explicit, sonst fallback, sonst Resolve(nil).
func (c *ConfigCache) ResolveWithFallback(explicit, fallback *core.Config) *core.Config {
	if explicit != nil {
		return explicit
	}
	if fallback != nil {
		return fallback
	}
	return c.Resolve(nil)
}

// ResolveClientID liefert explizite Client-ID, sonst Umgebungsvariable, sonst Default.
func ResolveClientID(explicit, envKey, defaultID string, cfg *core.Config) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	if v := ReadEnvKey(cfg, envKey); v != "" {
		return v
	}
	return defaultID
}

// SleepContext wartet d mit optionaler benutzerdefinierter Sleep-Funktion und respektiert ctx.Done().
func SleepContext(ctx context.Context, d time.Duration, custom func(context.Context, time.Duration) error) error {
	if d <= 0 {
		return nil
	}
	if custom != nil {
		return custom(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SaveProviderAuthMode persistiert providers.<presetName>.extras.auth in der globalen Konfiguration.
func SaveProviderAuthMode(cfg *core.Config, presetName, mode, label string) error {
	if cfg == nil {
		var err error
		cfg, err = core.DefaultConfig()
		if err != nil || cfg == nil {
			return errors.New("keine Konfiguration zum Speichern des " + label + "-Auth-Modus verfügbar")
		}
	}
	return cfg.Save(map[string]any{
		"providers": map[string]any{
			presetName: map[string]any{
				"extras": map[string]any{
					"auth": mode,
				},
			},
		},
	}, true)
}

// IsSubscriptionAuthActive prüft, ob ein Provider-Request im OAuth-Subscription-Modus authentifiziert werden soll.
func IsSubscriptionAuthActive(mode, resolvedKey string, req *http.Request, toks EnvTokens, urlMatch func(*url.URL) bool, authHeaders ...string) bool {
	switch mode {
	case "oauth":
		return true
	case "api-key", "apikey", "api_key":
		return false
	}
	if strings.TrimSpace(resolvedKey) != "" {
		return false
	}
	if req != nil {
		for _, hdr := range authHeaders {
			if strings.TrimSpace(req.Header.Get(hdr)) != "" {
				return false
			}
		}
	}
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return false
	}
	return req != nil && urlMatch != nil && urlMatch(req.URL)
}

type chooseProviderStateKey struct {
	preset string
}

type chooseProviderState struct {
	selected bool
}

func makeChooseProviderStateKey(presetName string) chooseProviderStateKey {
	return chooseProviderStateKey{preset: strings.ToLower(strings.TrimSpace(presetName))}
}

// WrapProviderInputRun unterdrückt den generischen API-Key-Prompt im /provider-Dialog,
// sobald das angegebene Provider-Preset gewählt wurde.
func WrapProviderInputRun(call *core.Call, next func() error, presetName string) error {
	if call == nil || call.Context == nil || len(call.Args) == 0 {
		return next()
	}
	state, _ := call.Context.Value(makeChooseProviderStateKey(presetName)).(*chooseProviderState)
	if state == nil {
		return next()
	}
	box, ok := call.Args[0].(core.DialogLabeler)
	if !ok || box == nil {
		return next()
	}
	label := box.DialogLabel()
	if label == "Provider" {
		err := next()
		if err == nil {
			if s, ok := call.Result.(string); ok && strings.EqualFold(strings.TrimSpace(s), presetName) {
				state.selected = true
			}
		}
		return err
	}
	if state.selected && strings.HasPrefix(label, "API Key (") {
		call.SetResult("")
		return nil
	}
	return next()
}

// WrapChooseProvider umschließt model.choose_provider für OAuth-fähige Provider-Presets
// und ruft onChosen auf, wenn das Preset interaktiv gewählt wurde.
func WrapChooseProvider(
	call *core.Call,
	next func() error,
	presetName string,
	explicitCfg *core.Config,
	cache *ConfigCache,
	onChosen func(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error,
) error {
	if call == nil {
		return next()
	}
	origCtx := call.Context
	if origCtx == nil {
		origCtx = context.Background()
	}

	var cfg *core.Config
	var hooks *core.HookRegistry
	var ui *core.UI
	if len(call.Args) > 1 {
		cfg, _ = call.Args[1].(*core.Config)
	}
	if len(call.Args) > 2 {
		hooks, _ = call.Args[2].(*core.HookRegistry)
	}
	if len(call.Args) > 3 {
		ui, _ = call.Args[3].(*core.UI)
	}
	if ui == nil {
		ui = core.DefaultUI
	}

	if !core.Asking(origCtx, hooks, ui) {
		return next()
	}

	state := &chooseProviderState{}
	call.Context = context.WithValue(origCtx, makeChooseProviderStateKey(presetName), state)
	err := next()
	call.Context = origCtx
	if err != nil {
		return err
	}
	if call.Err != nil {
		return call.Err
	}

	chosen, _ := call.Result.(string)
	if !strings.EqualFold(strings.TrimSpace(chosen), presetName) {
		return nil
	}

	switch {
	case explicitCfg != nil:
		cfg = explicitCfg
	case cfg != nil:
		cache.Remember(cfg)
	default:
		cfg = cache.Resolve(nil)
	}
	if !core.Asking(origCtx, hooks, ui) {
		return nil
	}

	return onChosen(origCtx, call, cfg, hooks, ui)
}

// IsHTTPSHost prüft, ob u eine HTTPS-URL auf einer der angegebenen Domains oder deren Subdomains ist.
func IsHTTPSHost(u *url.URL, domains ...string) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || strings.HasPrefix(host, ".") {
		return false
	}
	for _, domain := range domains {
		d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "."))
		if d == "" {
			continue
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// DefaultHTTPClient liefert den ersten nicht-nil Client oder einen neuen Client mit timeout.
func DefaultHTTPClient(timeout time.Duration, clients ...*http.Client) *http.Client {
	for _, c := range clients {
		if c != nil {
			return c
		}
	}
	return &http.Client{Timeout: timeout}
}
