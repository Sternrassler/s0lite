package kimi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (a *kimiAdapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (auth.TokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return auth.TokenResponse{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}
	return auth.ExchangeRefreshTokenForm(
		ctx,
		auth.DefaultHTTPClient(30*time.Second, a.HTTPClient),
		a.tokenURL(),
		clientID,
		"",
		refreshToken,
		"Kimi-OAuth",
	)
}

func (a *kimiAdapter) ensureFreshToken(ctx context.Context, cfg *core.Config) (string, error) {
	return auth.EnsureFreshEnvToken(ctx, cfg, &a.authMu, auth.RefreshTokenSpec{
		TokenSpec:      tokenSpec,
		Now:            a.Now,
		RefreshSkew:    RefreshSkew,
		FallbackJWTExp: true,
		MissingMsg:     "nicht bei Kimi angemeldet (keine Kimi-OAuth-Tokens gefunden) – wähle kimi im interaktiven /provider-Dialog zur Anmeldung",
		ExpiredMsg:     "Kimi-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden",
		RefreshErrFmt:  "Kimi-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden",
		Refresh:        a.refreshAccessToken,
	})
}

func (a *kimiAdapter) requestDeviceCodeWithBase(ctx context.Context, cfg *core.Config, httpClient *http.Client, baseURL string) (deviceCodeGrant, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = auth.DefaultHTTPClient(30*time.Second, a.HTTPClient)
	}
	clientID := a.clientID(cfg)
	if clientID == "" {
		return deviceCodeGrant{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}

	form := url.Values{}
	form.Set("client_id", clientID)
	if scopes := a.scopes(cfg); len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, func() string {
		if u := strings.TrimSpace(a.DeviceURL); u != "" {
			return u
		}
		return baseURL + DefaultDeviceAuthPath
	}(), strings.NewReader(form.Encode()))
	if err != nil {
		return deviceCodeGrant{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return deviceCodeGrant{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return deviceCodeGrant{}, err
	}

	var parsed deviceCodeResponse
	unmarshalErr := json.Unmarshal(raw, &parsed)
	if resp.StatusCode >= 400 {
		msg := auth.ParseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
		return deviceCodeGrant{}, fmt.Errorf("Device-Code-Anfrage fehlgeschlagen (HTTP %d): %s", resp.StatusCode, msg)
	}
	if unmarshalErr != nil {
		return deviceCodeGrant{}, fmt.Errorf("Device-Code-Antwort ungültig: %w", unmarshalErr)
	}

	deviceCode := strings.TrimSpace(parsed.DeviceCode)
	userCode := strings.TrimSpace(parsed.UserCode)
	verifyURL := strings.TrimSpace(parsed.VerificationURIComplete)
	if verifyURL == "" {
		verifyURL = strings.TrimSpace(parsed.VerificationURI)
	}
	if verifyURL == "" {
		verifyURL = strings.TrimSpace(parsed.VerificationURL)
	}
	if verifyURL == "" {
		verifyURL = baseURL + "/activate"
	}
	if deviceCode == "" || userCode == "" {
		return deviceCodeGrant{}, errors.New("Device-Code-Antwort unvollständig")
	}

	return deviceCodeGrant{
		deviceCode: deviceCode,
		userCode:   userCode,
		verifyURL:  verifyURL,
		interval:   parseDurationSeconds(parsed.Interval, defaultPollInterval),
		expiresIn:  parseDurationSeconds(parsed.ExpiresIn, DeviceCodeTTL),
	}, nil
}

func (a *kimiAdapter) pollDeviceTokenWithBase(ctx context.Context, cfg *core.Config, httpClient *http.Client, baseURL string, deviceCode string, interval time.Duration) (auth.TokenResponse, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = auth.DefaultHTTPClient(30*time.Second, a.HTTPClient)
	}
	if interval <= 0 {
		interval = defaultPollInterval
	}
	clientID := a.clientID(cfg)
	if clientID == "" {
		return auth.TokenResponse{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
	form.Set("device_code", deviceCode)
	form.Set("client_id", clientID)
	encodedForm := form.Encode()
	tokenEndpoint := func() string {
		if u := strings.TrimSpace(a.TokenURL); u != "" {
			return u
		}
		return baseURL + DefaultTokenPath
	}()

	for {
		if err := a.sleep(ctx, interval); err != nil {
			return auth.TokenResponse{}, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(encodedForm))
		if err != nil {
			return auth.TokenResponse{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return auth.TokenResponse{}, ctx.Err()
			}
			return auth.TokenResponse{}, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return auth.TokenResponse{}, readErr
		}

		var parsed auth.TokenResponse
		_ = json.Unmarshal(raw, &parsed)

		errCode := strings.ToLower(auth.ExtractOAuthErrorCode(parsed.Error))
		switch errCode {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			interval += 5 * time.Second
			continue
		}
		if resp.StatusCode >= 400 {
			msg := auth.ParseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
			return auth.TokenResponse{}, fmt.Errorf("Device-Login fehlgeschlagen (HTTP %d): %s", resp.StatusCode, msg)
		}
		if errCode != "" {
			msg := auth.ParseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
			return auth.TokenResponse{}, fmt.Errorf("Device-Login fehlgeschlagen: %s", msg)
		}
		if strings.TrimSpace(parsed.AccessToken) == "" {
			return auth.TokenResponse{}, errors.New("Device-Login-Antwort enthält kein access_token")
		}
		return parsed, nil
	}
}

func (a *kimiAdapter) wrapInputRun(call *core.Call, next func() error) error {
	return auth.WrapProviderInputRun(call, next, PresetName)
}

func (a *kimiAdapter) wrapChooseProvider(call *core.Call, next func() error) error {
	return auth.WrapChooseProvider(call, next, PresetName, a.Config, &a.cfgCache, a.handleChooseProvider)
}

func (a *kimiAdapter) handleChooseProvider(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)
	return auth.HandleChooseAuthMode(ctx, call, cfg, hooks, ui, auth.ChooseAuthModeSpec{
		PresetName:    PresetName,
		ProviderLabel: "Kimi",
		DialogLabel:   "Kimi Auth",
		DialogNote:    "Authentifizierungsmethode für Kimi wählen",
		APIKeyDesc:    "Kimi API-Key ($KIMI_API_KEY)",
		OAuthChoices: []auth.OAuthModeChoice{
			{
				Value:       authModeOAuth,
				Label:       "Kimi-Subscription-OAuth (kimi.com)",
				Description: "Kimi Subscription (OAuth Device-Code Login via auth.kimi.com)",
				Aliases:     []string{"kimi-subscription-oauth", "subscription"},
				Current:     func(curMode string) bool { return curMode == authModeOAuth && a.authBaseURL() != DefaultAuthBaseURLAI },
				OnSelect: func(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
					return a.handleDeviceLogin(ctx, call, cfg, hooks, ui, DefaultAuthBaseURL)
				},
			},
			{
				Value:       authModeOAuthAI,
				Label:       "Kimi-Subscription-OAuth (kimi.ai)",
				Description: "Kimi Code (OAuth Device-Code Login via auth.kimi.ai)",
				Current:     func(curMode string) bool { return curMode == authModeOAuth && a.authBaseURL() == DefaultAuthBaseURLAI },
				OnSelect: func(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
					return a.handleDeviceLogin(ctx, call, cfg, hooks, ui, DefaultAuthBaseURLAI)
				},
			},
		},
		DefaultKeyEnv:    "KIMI_API_KEY",
		TokenSpec:        tokenSpec,
		CurrentMode:      auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg),
		EffectiveKeyExpr: prov.EffectiveKey(),
	})
}

func formatTTL(d time.Duration) string {
	if d <= 0 {
		d = DeviceCodeTTL
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return d.Round(time.Second).String()
}

func (a *kimiAdapter) handleDeviceLogin(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, targetAuthBaseURL string) error {
	proceed, err := auth.PromptKeepOrNewOAuthLogin(ctx, call, cfg, hooks, ui, tokenSpec, PresetName, "Kimi", "Kimi Subscription OAuth Login", "Bestehender Kimi-OAuth-Login gefunden", "Mit neuem Device-Code anmelden")
	if err != nil || !proceed {
		return err
	}

	var customHTTP *http.Client
	if a != nil {
		customHTTP = a.HTTPClient
	}
	httpClient := auth.DefaultHTTPClient(30*time.Second, customHTTP)
	baseURL := strings.TrimSpace(targetAuthBaseURL)
	if a != nil && strings.TrimSpace(a.AuthBaseURL) != "" {
		baseURL = strings.TrimRight(strings.TrimSpace(a.AuthBaseURL), "/")
	} else if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	grant, err := a.requestDeviceCodeWithBase(ctx, cfg, httpClient, baseURL)
	if err != nil {
		return fmt.Errorf("Kimi-Device-Code-Anfrage fehlgeschlagen: %s", termtext.SanitizeTerminalText(err.Error()))
	}

	safeURL := termtext.SanitizeTerminalText(grant.verifyURL)
	safeCode := termtext.SanitizeTerminalText(grant.userCode)
	ttlLabel := formatTTL(grant.expiresIn)

	if ui != nil {
		ui.Write(fmt.Sprintf("Kimi-OAuth-Anmeldung im Browser öffnen:\n%s (Code: %s)\n", safeURL, safeCode), core.WriteOptions{})
	}

	box := core.NewBox()
	box.Label = "Kimi Device Login"
	box.KeysOnly = true
	box.Note = termtext.SanitizeTerminalText(fmt.Sprintf(
		"Öffne %s und gib Code %s ein (gültig %s). Warte auf Anmeldung (Esc zum Abbrechen)...",
		safeURL, safeCode, ttlLabel,
	))

	pollCtx, pollCancel := context.WithTimeout(ctx, grant.expiresIn)
	defer pollCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	pollDone := make(chan struct{})
	var (
		loginTok auth.TokenResponse
		loginOK  bool
		loginErr error
	)
	go func() {
		defer close(pollDone)
		tok, err := a.pollDeviceTokenWithBase(pollCtx, cfg, httpClient, baseURL, grant.deviceCode, grant.interval)
		if err != nil {
			loginErr = err
			dialogCancel()
			return
		}
		loginTok = tok
		loginOK = true
		dialogCancel()
	}()

	_, cancelled, dlgErr := core.RunDialog(dialogCtx, hooks, ui, box)
	pollCancel()
	<-pollDone

	if cancelled {
		call.SetResult("")
		return nil
	}
	if loginOK {
		if err := auth.SaveEnvTokens(cfg, tokenSpec, loginTok.AccessToken, loginTok.RefreshToken, auth.ComputeExpiresAt(core.Now(a.Now), loginTok.ExpiresIn)); err != nil {
			return err
		}
		if strings.TrimSpace(targetAuthBaseURL) != "" {
			if err := cfg.SetEnv(EnvAuthBaseURL, targetAuthBaseURL); err != nil {
				return err
			}
		}
		return auth.SaveProviderAuthMode(cfg, PresetName, authModeOAuth, "Kimi")
	}
	if dlgErr != nil && !errors.Is(dlgErr, context.Canceled) && !errors.Is(dlgErr, context.DeadlineExceeded) {
		return dlgErr
	}
	if loginErr != nil {
		if errors.Is(loginErr, context.Canceled) && ctx.Err() == nil {
			call.SetResult("")
			return nil
		}
		if errors.Is(loginErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("Kimi-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Geräte-Anmeldung")
		}
		return fmt.Errorf("Kimi-OAuth-Login fehlgeschlagen: %s", termtext.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return errors.New("Kimi-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Geräte-Anmeldung")
	}
	return nil
}
