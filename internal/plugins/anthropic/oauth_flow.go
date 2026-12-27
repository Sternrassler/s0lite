package anthropic

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (a *Adapter) startPKCELogin(cfg *core.Config) (*auth.PKCELoginSession, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return nil, fmt.Errorf("keine Anthropic-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}
	return auth.StartPKCELogin(auth.PKCELoginOptions{
		BaseAuthURL:        a.authURL(),
		ClientID:           clientID,
		Scopes:             a.scopes(cfg),
		RedirectHost:       "localhost",
		ValidateHostHeader: true,
		Exchange: func(ctx context.Context, code, state, redirectURI, verifier string) (auth.TokenResponse, error) {
			return a.exchangeAuthCode(ctx, cfg, code, state, redirectURI, verifier)
		},
	})
}

func (a *Adapter) wrapInputRun(call *core.Call, next func() error) error {
	if call == nil || call.Context == nil || len(call.Args) == 0 {
		return next()
	}
	state, _ := call.Context.Value(chooseProviderStateKey{}).(*chooseProviderState)
	if state == nil {
		return next()
	}
	box, ok := call.Args[0].(core.DialogLabeler)
	if !ok || box == nil {
		return next()
	}
	label := box.DialogLabel()
	if label == "" {
		return next()
	}
	if label == "Provider" {
		err := next()
		if err == nil {
			if s, ok := call.Result.(string); ok && strings.EqualFold(strings.TrimSpace(s), PresetName) {
				state.selectedAnthropic = true
			}
		}
		return err
	}
	if state.selectedAnthropic && strings.HasPrefix(label, "API Key (") {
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

	if !core.Asking(origCtx, hooks, ui) {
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
	if !core.Asking(origCtx, hooks, ui) {
		return nil
	}

	return a.handleChooseProvider(origCtx, call, cfg, hooks, ui)
}

func (a *Adapter) handleChooseProvider(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)
	curMode := auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg)
	if curMode == "" {
		toks := auth.ReadEnvTokens(cfg, tokenSpec)
		if strings.TrimSpace(core.Resolve(prov.EffectiveKey())) == "" && (toks.AccessToken != "" || toks.RefreshToken != "") {
			curMode = authModeOAuth
		} else {
			curMode = authModeAPIKey
		}
	}

	modeBox := core.NewBox()
	modeBox.Label = "Anthropic Auth"
	modeBox.Note = "Authentifizierungsmethode für Anthropic wählen"
	modeBox.Choices = []core.Choice{
		{
			Value:       authModeAPIKey,
			Label:       "API-Key",
			Description: "Anthropic API-Key ($ANTHROPIC_API_KEY)",
			Current:     curMode != authModeOAuth,
		},
		{
			Value:       authModeOAuth,
			Label:       "Claude-Subscription-OAuth",
			Description: "Claude Pro/Max Subscription (OAuth 2.0 PKCE)",
			Current:     curMode == authModeOAuth,
		},
	}

	selectedMode, cancelled, dlgErr := core.RunDialog(ctx, hooks, ui, modeBox)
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
	case authModeOAuth, "claude-subscription-oauth", "subscription":
		return a.handleOAuthLogin(ctx, call, cfg, hooks, ui)
	default:
		call.SetResult("")
		return nil
	}
}

func (a *Adapter) handleAPIKeyAuth(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, prov llm.Provider) error {
	keyExpr := prov.EffectiveKey()
	if keyExpr == "" {
		keyExpr = "$ANTHROPIC_API_KEY"
	}
	keyDisplay := keyExpr
	if !strings.HasPrefix(keyExpr, "$") {
		keyDisplay = "configured"
	}
	resolved := keyExpr
	envName := "ANTHROPIC_API_KEY"
	if strings.HasPrefix(keyExpr, "$") {
		resolved = core.Resolve(keyExpr)
		envName = keyExpr[1:]
	}

	if resolved != "" {
		actBox := core.NewBox()
		actBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
		actBox.Choices = []core.Choice{
			{Value: "use", Label: "use", Description: fmt.Sprintf("Use existing key (%s)", keyDisplay)},
			{Value: "change", Label: "change", Description: "Enter a new API key"},
		}
		act, actCancelled, actErr := core.RunDialog(ctx, hooks, ui, actBox)
		if actErr != nil {
			return actErr
		}
		if actCancelled {
			call.SetResult("")
			return nil
		}
		if strings.EqualFold(strings.TrimSpace(act), "change") {
			secBox := core.NewBox()
			secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
			secBox.Secret = true
			newKey, secCancelled, secErr := core.RunDialog(ctx, hooks, ui, secBox)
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
		secBox := core.NewBox()
		secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
		secBox.Secret = true
		newKey, secCancelled, secErr := core.RunDialog(ctx, hooks, ui, secBox)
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

	return setAnthropicAuthMode(cfg, authModeAPIKey)
}

func (a *Adapter) handleOAuthLogin(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	if toks.AccessToken != "" || toks.RefreshToken != "" {
		choiceBox := core.NewBox()
		choiceBox.Label = "Claude Subscription OAuth Login"
		choiceBox.Note = core.SanitizeTerminalText("Bestehender Claude-OAuth-Login gefunden")
		choiceBox.Choices = []core.Choice{
			{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
			{Value: "new", Label: "new", Description: "Neuen Claude-OAuth-Login starten"},
		}
		act, cancelled, dlgErr := core.RunDialog(ctx, hooks, ui, choiceBox)
		if dlgErr != nil {
			return dlgErr
		}
		if cancelled {
			call.SetResult("")
			return nil
		}
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "", "keep", "use":
			return setAnthropicAuthMode(cfg, authModeOAuth)
		}
	}

	sess, err := a.startPKCELogin(cfg)
	if err != nil {
		return fmt.Errorf("Claude-OAuth-Start fehlgeschlagen: %s", core.SanitizeTerminalText(err.Error()))
	}
	defer sess.Close()

	safeURL := core.SanitizeTerminalText(sess.AuthURL)
	if ui != nil {
		ui.Write(fmt.Sprintf("Claude-OAuth-Anmeldung im Browser öffnen:\n%s\n", safeURL), core.WriteOptions{})
	}

	box := core.NewBox()
	box.Label = "Claude Subscription OAuth Login"
	box.KeysOnly = true
	box.Note = core.SanitizeTerminalText(fmt.Sprintf(
		"Browser-Login (Esc zum Abbrechen): %s",
		safeURL,
	))

	loginCtx, loginCancel := context.WithTimeout(ctx, a.effectiveLoginTimeout())
	defer loginCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	loginDone := make(chan struct{})
	var (
		loginTok auth.TokenResponse
		loginOK  bool
		loginErr error
	)
	go func() {
		defer close(loginDone)
		tok, err := sess.WaitAndExchange(loginCtx)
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
	loginCancel()
	sess.Close()
	<-loginDone

	if cancelled {
		call.SetResult("")
		return nil
	}
	if loginOK {
		if err := auth.SaveEnvTokens(cfg, tokenSpec, loginTok.AccessToken, loginTok.RefreshToken, auth.ComputeExpiresAt(a.now(), loginTok.ExpiresIn)); err != nil {
			return err
		}
		return setAnthropicAuthMode(cfg, authModeOAuth)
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
			return errors.New("Claude-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung")
		}
		return fmt.Errorf("Claude-OAuth-Login fehlgeschlagen: %s", core.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return errors.New("Claude-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung")
	}
	return nil
}
