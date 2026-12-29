package auth

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

// IsOAuthMode entscheidet konsistent zwischen explizitem Auth-Modus,
// vorhandenem API-Key/Header und automatischem OAuth-Fallback auf passende Ziel-URLs.
func IsOAuthMode(mode string, hasKey, hasAuthHeader bool, targetURL *url.URL, toks EnvTokens, urlMatch func(*url.URL) bool) bool {
	switch mode {
	case "oauth":
		return true
	case "api-key", "api_key", "apikey":
		return false
	}
	if hasKey || hasAuthHeader {
		return false
	}
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return false
	}
	return targetURL != nil && urlMatch != nil && urlMatch(targetURL)
}

// validateStaticToken prüft, ob mindestens ein Token vorhanden ist und ein Access-Token
// ohne Refresh-Token noch nicht abgelaufen ist.
func validateStaticToken(toks EnvTokens, now time.Time, fallbackJWTExp bool, missingMsg, expiredMsg string) error {
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return errors.New(missingMsg)
	}
	if toks.RefreshToken != "" {
		return nil
	}
	if strings.TrimSpace(toks.ExpiresAt) != "" {
		if exp, ok := parseExpiresAt(toks.ExpiresAt); ok && !exp.After(now) {
			return errors.New(expiredMsg)
		}
		return nil
	}
	if fallbackJWTExp {
		if expUnix, ok := parseJWTExp(toks.AccessToken); ok && !time.Unix(expUnix, 0).After(now) {
			return errors.New(expiredMsg)
		}
	}
	return nil
}

func needsTokenRefresh(toks EnvTokens, now time.Time, skew time.Duration, fallbackJWTExp bool) bool {
	if !fallbackJWTExp || strings.TrimSpace(toks.ExpiresAt) != "" || toks.RefreshToken == "" || toks.AccessToken == "" {
		return needsRefresh(toks, now, skew)
	}
	if expUnix, ok := parseJWTExp(toks.AccessToken); ok {
		return time.Unix(expUnix, 0).Sub(now) < skew
	}
	return false
}

// RefreshTokenSpec beschreibt Parameter für die singleflight-gesicherte OAuth-Token-Erneuerung.
type RefreshTokenSpec struct {
	TokenSpec      EnvTokenSpec
	Now            func() time.Time
	RefreshSkew    time.Duration
	FallbackJWTExp bool
	MissingMsg     string
	ExpiredMsg     string
	RefreshErrFmt  string
	Refresh        func(ctx context.Context, cfg *core.Config, refreshToken string) (TokenResponse, error)
}

// EnsureFreshEnvToken liefert ein gültiges Access-Token aus .env und erneuert es bei Bedarf
// threadsicher per Double-Checked-Locking.
func EnsureFreshEnvToken(ctx context.Context, cfg *core.Config, mu *sync.Mutex, spec RefreshTokenSpec) (string, error) {
	now := core.Now(spec.Now)
	toks := ReadEnvTokens(cfg, spec.TokenSpec)
	if err := validateStaticToken(toks, now, spec.FallbackJWTExp, spec.MissingMsg, spec.ExpiredMsg); err != nil {
		return "", err
	}
	if !needsTokenRefresh(toks, now, spec.RefreshSkew, spec.FallbackJWTExp) {
		return toks.AccessToken, nil
	}

	mu.Lock()
	defer mu.Unlock()

	now = core.Now(spec.Now)
	toks = ReadEnvTokens(cfg, spec.TokenSpec)
	if err := validateStaticToken(toks, now, spec.FallbackJWTExp, spec.MissingMsg, spec.ExpiredMsg); err != nil {
		return "", err
	}
	if !needsTokenRefresh(toks, now, spec.RefreshSkew, spec.FallbackJWTExp) {
		return toks.AccessToken, nil
	}

	res, err := spec.Refresh(ctx, cfg, toks.RefreshToken)
	if err != nil {
		return "", fmt.Errorf(spec.RefreshErrFmt, err)
	}
	newRefresh := strings.TrimSpace(res.RefreshToken)
	if newRefresh == "" {
		newRefresh = toks.RefreshToken
	}
	if err := SaveEnvTokens(cfg, spec.TokenSpec, res.AccessToken, newRefresh, ComputeExpiresAt(now, res.ExpiresIn)); err != nil {
		return "", err
	}
	return strings.TrimSpace(res.AccessToken), nil
}

// OAuthModeChoice beschreibt eine auswählbare OAuth-Variante im Auth-Modus-Dialog.
type OAuthModeChoice struct {
	Value       string
	Label       string
	Description string
	Aliases     []string
	Current     func(curMode string) bool
	OnSelect    func(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error
}

// ChooseAuthModeSpec konfiguriert den interaktiven Auth-Modus-Dialog (API-Key vs. OAuth)
// eines Provider-Plugins.
type ChooseAuthModeSpec struct {
	PresetName       string
	ProviderLabel    string
	DialogLabel      string
	DialogNote       string
	APIKeyDesc       string
	OAuthChoices     []OAuthModeChoice
	DefaultKeyEnv    string
	TokenSpec        EnvTokenSpec
	CurrentMode      string
	EffectiveKeyExpr string
}

// HandleChooseAuthMode zeigt die Auswahl zwischen API-Key und Subscription-OAuth
// und delegiert anschließend an den jeweiligen Flow.
func HandleChooseAuthMode(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, spec ChooseAuthModeSpec) error {
	curMode := spec.CurrentMode
	if curMode == "" {
		toks := ReadEnvTokens(cfg, spec.TokenSpec)
		if strings.TrimSpace(core.Resolve(spec.EffectiveKeyExpr)) == "" && (toks.AccessToken != "" || toks.RefreshToken != "") {
			curMode = "oauth"
		} else {
			curMode = "api-key"
		}
	}

	modeBox := core.NewBox()
	modeBox.Label = spec.DialogLabel
	modeBox.Note = spec.DialogNote
	choices := make([]core.Choice, 0, 1+len(spec.OAuthChoices))
	choices = append(choices, core.Choice{
		Value:       "api-key",
		Label:       "API-Key",
		Description: spec.APIKeyDesc,
		Current:     curMode != "oauth",
	})
	for _, oc := range spec.OAuthChoices {
		isCur := curMode == "oauth"
		if oc.Current != nil {
			isCur = oc.Current(curMode)
		}
		choices = append(choices, core.Choice{
			Value:       oc.Value,
			Label:       oc.Label,
			Description: oc.Description,
			Current:     isCur,
		})
	}
	modeBox.Choices = choices

	selectedMode, cancelled, dlgErr := core.RunDialog(ctx, hooks, ui, modeBox)
	if dlgErr != nil {
		return dlgErr
	}
	if cancelled {
		call.SetResult("")
		return nil
	}

	normalized := strings.ToLower(strings.TrimSpace(selectedMode))
	switch normalized {
	case "api_key", "api-key", "apikey":
		return handleAPIKeyAuth(ctx, call, cfg, hooks, ui, spec.PresetName, spec.ProviderLabel, spec.DefaultKeyEnv, spec.EffectiveKeyExpr)
	}
	for _, oc := range spec.OAuthChoices {
		if normalized == oc.Value {
			return oc.OnSelect(ctx, call, cfg, hooks, ui)
		}
		if slices.Contains(oc.Aliases, normalized) {
			return oc.OnSelect(ctx, call, cfg, hooks, ui)
		}
	}
	call.SetResult("")
	return nil
}

// handleAPIKeyAuth führt den interaktiven API-Key-Dialog (beibehalten/ersetzen/neu eingeben)
// und speichert Schlüssel sowie Auth-Modus "api-key".
func handleAPIKeyAuth(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, presetName, providerLabel, defaultEnvName, effectiveKeyExpr string) error {
	keyExpr := effectiveKeyExpr
	if keyExpr == "" {
		keyExpr = "$" + defaultEnvName
	}
	keyDisplay := keyExpr
	if !strings.HasPrefix(keyExpr, "$") {
		keyDisplay = "configured"
	}
	resolved := keyExpr
	envName := defaultEnvName
	if strings.HasPrefix(keyExpr, "$") {
		resolved = core.Resolve(keyExpr)
		envName = keyExpr[1:]
	}

	needNewKey := resolved == ""
	if !needNewKey {
		actBox := core.NewBox()
		actBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
		actBox.Choices = []core.Choice{
			{Value: "use", Label: "use", Description: fmt.Sprintf("Use existing key (%s)", keyDisplay)},
			{Value: "change", Label: "change", Description: "Enter a new API key"},
		}
		act, cancelled, dlgErr := core.RunDialog(ctx, hooks, ui, actBox)
		if dlgErr != nil {
			return dlgErr
		}
		if cancelled {
			call.SetResult("")
			return nil
		}
		needNewKey = strings.EqualFold(strings.TrimSpace(act), "change") || strings.EqualFold(strings.TrimSpace(act), "new")
	}

	if needNewKey {
		cancelled, err := promptAndSaveNewAPIKey(ctx, cfg, hooks, ui, keyDisplay, envName, presetName, resolved, keyExpr)
		if err != nil {
			return err
		}
		if cancelled {
			call.SetResult("")
			return nil
		}
	}

	return SaveProviderAuthMode(cfg, presetName, "api-key", providerLabel)
}

func promptAndSaveNewAPIKey(ctx context.Context, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, keyDisplay, envName, presetName, resolved, keyExpr string) (bool, error) {
	secBox := core.NewBox()
	secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
	secBox.Secret = true
	newKey, secCancelled, secErr := core.RunDialog(ctx, hooks, ui, secBox)
	if secErr != nil {
		return false, secErr
	}
	if secCancelled {
		return true, nil
	}
	if strings.TrimSpace(newKey) == "" {
		return false, nil
	}
	if err := cfg.SetEnv(envName, newKey); err != nil {
		return false, err
	}
	if resolved != "" && !strings.HasPrefix(keyExpr, "$") {
		patch := map[string]any{"providers": map[string]any{presetName: map[string]any{"key": "$" + envName}}}
		if err := cfg.Save(patch, true); err != nil {
			return false, err
		}
	}
	return false, nil
}

// PromptKeepOrNewOAuthLogin fragt bei bestehenden OAuth-Tokens, ob der Login beibehalten
// oder neu gestartet werden soll. Liefert proceed=true, wenn ein neuer Login gestartet werden soll.
func PromptKeepOrNewOAuthLogin(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, spec EnvTokenSpec, presetName, providerLabel, dialogLabel, note, newDesc string) (bool, error) {
	toks := ReadEnvTokens(cfg, spec)
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return true, nil
	}
	choiceBox := core.NewBox()
	choiceBox.Label = dialogLabel
	choiceBox.Note = termtext.SanitizeTerminalText(note)
	choiceBox.Choices = []core.Choice{
		{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
		{Value: "new", Label: "new", Description: newDesc},
	}
	act, cancelled, dlgErr := core.RunDialog(ctx, hooks, ui, choiceBox)
	if dlgErr != nil {
		return false, dlgErr
	}
	if cancelled {
		call.SetResult("")
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(act)) {
	case "", "keep", "use":
		return false, SaveProviderAuthMode(cfg, presetName, "oauth", providerLabel)
	default:
		return true, nil
	}
}

// ResolveTokenExpiry ermittelt den Ablaufzeitpunkt aus ExpiresAt oder optional per JWT-exp-Fallback.
func ResolveTokenExpiry(toks EnvTokens, fallbackJWTExp bool) (time.Time, bool) {
	if strings.TrimSpace(toks.ExpiresAt) != "" {
		return parseExpiresAt(toks.ExpiresAt)
	}
	if fallbackJWTExp {
		if expUnix, ok := parseJWTExp(toks.AccessToken); ok {
			return time.Unix(expUnix, 0), true
		}
	}
	return time.Time{}, false
}

// ParseDurationSeconds konvertiert einen dynamischen Sekundenwert (Zahl/String) in time.Duration
// oder liefert fallback bei ungültigen/nicht-positiven Werten.
func ParseDurationSeconds(v any, fallback time.Duration) time.Duration {
	if n := core.PositiveIntFromAny(v); n > 0 {
		return time.Duration(n) * time.Second
	}
	return fallback
}
