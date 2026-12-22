package kimi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (a *Adapter) exchangeFormToken(ctx context.Context, httpClient *http.Client, form url.Values) (tokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return tokenResponse{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return tokenResponse{}, err
	}
	var parsed tokenResponse
	_ = json.Unmarshal(raw, &parsed)

	if resp.StatusCode >= 400 {
		msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
		return tokenResponse{}, fmt.Errorf("Kimi-OAuth-Token-Fehler (HTTP %d): %s", resp.StatusCode, msg)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return tokenResponse{}, errors.New("Kimi-OAuth-Antwort enthält kein access_token")
	}
	return parsed, nil
}

func (a *Adapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (tokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	return a.exchangeFormToken(ctx, a.authHTTPClient(), form)
}

func (a *Adapter) ensureFreshToken(ctx context.Context, cfg *core.Config) (string, error) {
	toks := readTokensFromEnv(cfg)
	if err := a.validateStaticToken(toks); err != nil {
		return "", err
	}
	if !a.needsRefresh(toks) {
		return toks.accessToken, nil
	}

	a.authMu.Lock()
	defer a.authMu.Unlock()

	toks = readTokensFromEnv(cfg)
	if err := a.validateStaticToken(toks); err != nil {
		return "", err
	}
	if !a.needsRefresh(toks) {
		return toks.accessToken, nil
	}

	res, err := a.refreshAccessToken(ctx, cfg, toks.refreshToken)
	if err != nil {
		return "", fmt.Errorf("Kimi-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden", err)
	}
	newRefresh := strings.TrimSpace(res.RefreshToken)
	if newRefresh == "" {
		newRefresh = toks.refreshToken
	}
	if err := saveTokens(cfg, res.AccessToken, newRefresh, a.computeExpiresAt(res.ExpiresIn)); err != nil {
		return "", err
	}
	return strings.TrimSpace(res.AccessToken), nil
}

func (a *Adapter) requestDeviceCode(ctx context.Context, cfg *core.Config, httpClient *http.Client) (deviceCodeGrant, error) {
	return a.requestDeviceCodeWithBase(ctx, cfg, httpClient, a.authBaseURL())
}

func (a *Adapter) requestDeviceCodeWithBase(ctx context.Context, cfg *core.Config, httpClient *http.Client, baseURL string) (deviceCodeGrant, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = a.authHTTPClient()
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
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return deviceCodeGrant{}, err
	}

	var parsed deviceCodeResponse
	unmarshalErr := json.Unmarshal(raw, &parsed)
	if resp.StatusCode >= 400 {
		msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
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

func (a *Adapter) pollDeviceToken(ctx context.Context, cfg *core.Config, httpClient *http.Client, deviceCode string, interval time.Duration) (tokenResponse, error) {
	return a.pollDeviceTokenWithBase(ctx, cfg, httpClient, a.authBaseURL(), deviceCode, interval)
}

func (a *Adapter) pollDeviceTokenWithBase(ctx context.Context, cfg *core.Config, httpClient *http.Client, baseURL string, deviceCode string, interval time.Duration) (tokenResponse, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = a.authHTTPClient()
	}
	if interval <= 0 {
		interval = defaultPollInterval
	}
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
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
			return tokenResponse{}, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(encodedForm))
		if err != nil {
			return tokenResponse{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return tokenResponse{}, ctx.Err()
			}
			return tokenResponse{}, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return tokenResponse{}, readErr
		}

		var parsed tokenResponse
		_ = json.Unmarshal(raw, &parsed)

		errCode := strings.ToLower(extractOAuthErrorCode(parsed.Error))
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
			msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
			return tokenResponse{}, fmt.Errorf("Device-Login fehlgeschlagen (HTTP %d): %s", resp.StatusCode, msg)
		}
		if errCode != "" {
			msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
			return tokenResponse{}, fmt.Errorf("Device-Login fehlgeschlagen: %s", msg)
		}
		if strings.TrimSpace(parsed.AccessToken) == "" {
			return tokenResponse{}, errors.New("Device-Login-Antwort enthält kein access_token")
		}
		return parsed, nil
	}
}

func (a *Adapter) wrapInputRun(call *core.Call, next func() error) error {
	if call == nil || call.Context == nil || len(call.Args) == 0 {
		return next()
	}
	state, _ := call.Context.Value(chooseProviderStateKey{}).(*chooseProviderState)
	if state == nil {
		return next()
	}
	box, ok := call.Args[0].(*extensions.Box)
	if !ok || box == nil {
		return next()
	}
	if box.Label == "Provider" {
		err := next()
		if err == nil {
			if s, ok := call.Result.(string); ok && strings.EqualFold(strings.TrimSpace(s), PresetName) {
				state.selectedKimi = true
			}
		}
		return err
	}
	if state.selectedKimi && strings.HasPrefix(box.Label, "API Key (") {
		call.SetResult("")
		return nil
	}
	return next()
}

func (a *Adapter) wrapChooseProvider(call *core.Call, next func() error) error {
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
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}

	if !extensions.Asking(origCtx, hooks, ui) {
		return next()
	}

	state := &chooseProviderState{}
	call.Context = context.WithValue(origCtx, chooseProviderStateKey{}, state)
	err := next()
	call.Context = origCtx
	if err != nil {
		return err
	}
	if call.Err != nil {
		return call.Err
	}

	chosen, _ := call.Result.(string)
	if !strings.EqualFold(strings.TrimSpace(chosen), PresetName) {
		return nil
	}

	if a.Config != nil {
		cfg = a.Config
	} else if cfg != nil {
		a.rememberConfig(cfg)
	} else {
		cfg = a.config()
	}
	if !extensions.Asking(origCtx, hooks, ui) {
		return nil
	}

	return a.handleChooseProvider(origCtx, call, cfg, hooks, ui)
}

func (a *Adapter) handleChooseProvider(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)
	curMode := effectiveAuthMode(prov, cfg)
	if curMode == "" {
		toks := readTokensFromEnv(cfg)
		if strings.TrimSpace(core.Resolve(prov.EffectiveKey())) == "" && (toks.accessToken != "" || toks.refreshToken != "") {
			curMode = authModeOAuth
		} else {
			curMode = authModeAPIKey
		}
	}

	modeBox := extensions.NewBox()
	modeBox.Label = "Kimi Auth"
	modeBox.Note = "Authentifizierungsmethode für Kimi wählen"
	modeBox.Choices = []extensions.Choice{
		{
			Value:       authModeAPIKey,
			Label:       "API-Key",
			Description: "Kimi / Moonshot API-Key ($KIMI_API_KEY)",
			Current:     curMode != authModeOAuth,
		},
		{
			Value:       authModeOAuth,
			Label:       "Kimi-Subscription-OAuth (kimi.com)",
			Description: "Kimi Subscription (OAuth Device-Code Login via auth.kimi.com)",
			Current:     curMode == authModeOAuth && a.authBaseURL() != DefaultAuthBaseURLAI,
		},
		{
			Value:       authModeOAuthAI,
			Label:       "Kimi-Subscription-OAuth (kimi.ai)",
			Description: "Kimi Code (OAuth Device-Code Login via auth.kimi.ai)",
			Current:     curMode == authModeOAuth && a.authBaseURL() == DefaultAuthBaseURLAI,
		},
	}

	selectedMode, cancelled, dlgErr := extensions.RunDialog(ctx, hooks, ui, modeBox)
	if dlgErr != nil {
		return dlgErr
	}
	if cancelled || strings.TrimSpace(selectedMode) == "" {
		call.SetResult("")
		return nil
	}

	switch strings.ToLower(strings.TrimSpace(selectedMode)) {
	case authModeAPIKey, "api_key", "apikey":
		return a.handleAPIKeyAuth(ctx, call, cfg, hooks, ui, prov)
	case authModeOAuth, "kimi-subscription-oauth", "subscription":
		return a.handleDeviceLogin(ctx, call, cfg, hooks, ui, DefaultAuthBaseURL)
	case authModeOAuthAI:
		return a.handleDeviceLogin(ctx, call, cfg, hooks, ui, DefaultAuthBaseURLAI)
	default:
		call.SetResult("")
		return nil
	}
}

func (a *Adapter) handleAPIKeyAuth(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, prov llm.Provider) error {
	keyExpr := prov.EffectiveKey()
	if keyExpr == "" {
		keyExpr = "$KIMI_API_KEY"
	}
	keyDisplay := keyExpr
	if !strings.HasPrefix(keyExpr, "$") {
		keyDisplay = "configured"
	}
	resolved := keyExpr
	envName := "KIMI_API_KEY"
	if strings.HasPrefix(keyExpr, "$") {
		resolved = core.Resolve(keyExpr)
		envName = keyExpr[1:]
	}

	if resolved != "" {
		actBox := extensions.NewBox()
		actBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
		actBox.Choices = []extensions.Choice{
			{Value: "use", Label: "use", Description: fmt.Sprintf("Use existing key (%s)", keyDisplay)},
			{Value: "change", Label: "change", Description: "Enter a new API key"},
		}
		act, actCancelled, actErr := extensions.RunDialog(ctx, hooks, ui, actBox)
		if actErr != nil {
			return actErr
		}
		if actCancelled {
			call.SetResult("")
			return nil
		}
		if strings.EqualFold(strings.TrimSpace(act), "change") {
			secBox := extensions.NewBox()
			secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
			secBox.Secret = true
			newKey, secCancelled, secErr := extensions.RunDialog(ctx, hooks, ui, secBox)
			if secErr != nil {
				return secErr
			}
			if secCancelled {
				call.SetResult("")
				return nil
			}
			if strings.TrimSpace(newKey) != "" {
				if err := cfg.SetEnv(envName, newKey); err != nil {
					return err
				}
				if !strings.HasPrefix(keyExpr, "$") {
					_ = cfg.Save(map[string]any{"providers": map[string]any{PresetName: map[string]any{"key": "$" + envName}}}, true)
				}
			}
		}
	} else {
		secBox := extensions.NewBox()
		secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
		secBox.Secret = true
		newKey, secCancelled, secErr := extensions.RunDialog(ctx, hooks, ui, secBox)
		if secErr != nil {
			return secErr
		}
		if secCancelled {
			call.SetResult("")
			return nil
		}
		if strings.TrimSpace(newKey) != "" {
			if err := cfg.SetEnv(envName, newKey); err != nil {
				return err
			}
		}
	}

	return setKimiAuthMode(cfg, authModeAPIKey)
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

func (a *Adapter) handleDeviceLogin(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, targetAuthBaseURL string) error {
	toks := readTokensFromEnv(cfg)
	if toks.accessToken != "" || toks.refreshToken != "" {
		choiceBox := extensions.NewBox()
		choiceBox.Label = "Kimi Subscription OAuth Login"
		choiceBox.Note = core.SanitizeTerminalText("Bestehender Kimi-OAuth-Login gefunden")
		choiceBox.Choices = []extensions.Choice{
			{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
			{Value: "new", Label: "new", Description: "Mit neuem Device-Code anmelden"},
		}
		act, cancelled, dlgErr := extensions.RunDialog(ctx, hooks, ui, choiceBox)
		if dlgErr != nil {
			return dlgErr
		}
		if cancelled {
			call.SetResult("")
			return nil
		}
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "", "keep", "use":
			return setKimiAuthMode(cfg, authModeOAuth)
		}
	}

	httpClient := a.authHTTPClient()
	baseURL := strings.TrimSpace(targetAuthBaseURL)
	if a != nil && strings.TrimSpace(a.AuthBaseURL) != "" {
		baseURL = strings.TrimRight(strings.TrimSpace(a.AuthBaseURL), "/")
	} else if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	grant, err := a.requestDeviceCodeWithBase(ctx, cfg, httpClient, baseURL)
	if err != nil {
		return fmt.Errorf("Kimi-Device-Code-Anfrage fehlgeschlagen: %s", core.SanitizeTerminalText(err.Error()))
	}

	safeURL := core.SanitizeTerminalText(grant.verifyURL)
	safeCode := core.SanitizeTerminalText(grant.userCode)
	ttlLabel := formatTTL(grant.expiresIn)

	if ui != nil {
		ui.Write(fmt.Sprintf("Kimi-OAuth-Anmeldung im Browser öffnen:\n%s (Code: %s)\n", safeURL, safeCode), core.WriteOptions{})
	}

	box := extensions.NewBox()
	box.Label = "Kimi Device Login"
	box.KeysOnly = true
	box.Note = core.SanitizeTerminalText(fmt.Sprintf(
		"Öffne %s und gib Code %s ein (gültig %s). Warte auf Anmeldung (Esc zum Abbrechen)...",
		safeURL, safeCode, ttlLabel,
	))

	pollCtx, pollCancel := context.WithTimeout(ctx, grant.expiresIn)
	defer pollCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	pollDone := make(chan struct{})
	var (
		loginTok tokenResponse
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

	_, cancelled, dlgErr := extensions.RunDialog(dialogCtx, hooks, ui, box)
	pollCancel()
	<-pollDone

	if cancelled {
		call.SetResult("")
		return nil
	}
	if loginOK {
		if err := saveTokens(cfg, loginTok.AccessToken, loginTok.RefreshToken, a.computeExpiresAt(loginTok.ExpiresIn)); err != nil {
			return err
		}
		if strings.TrimSpace(targetAuthBaseURL) != "" {
			if err := cfg.SetEnv(EnvAuthBaseURL, targetAuthBaseURL); err != nil {
				return err
			}
		}
		return setKimiAuthMode(cfg, authModeOAuth)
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
		return fmt.Errorf("Kimi-OAuth-Login fehlgeschlagen: %s", core.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return errors.New("Kimi-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Geräte-Anmeldung")
	}
	return nil
}
