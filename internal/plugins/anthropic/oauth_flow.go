package anthropic

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (a *anthropicAdapter) startPKCELogin(cfg *core.Config) (*auth.PKCELoginSession, error) {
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

func (a *anthropicAdapter) wrapInputRun(call *core.Call, next func() error) error {
	return auth.WrapProviderInputRun(call, next, PresetName)
}

func (a *anthropicAdapter) wrapChooseProvider(call *core.Call, next func() error) error {
	return auth.WrapChooseProvider(call, next, PresetName, a.Config, &a.cfgCache, a.handleChooseProvider)
}

func (a *anthropicAdapter) handleChooseProvider(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)
	return auth.HandleChooseAuthMode(ctx, call, cfg, hooks, ui, auth.ChooseAuthModeSpec{
		PresetName:    PresetName,
		ProviderLabel: "Anthropic",
		DialogLabel:   "Anthropic Auth",
		DialogNote:    "Authentifizierungsmethode für Anthropic wählen",
		APIKeyDesc:    "Anthropic API-Key ($ANTHROPIC_API_KEY)",
		OAuthChoices: []auth.OAuthModeChoice{{
			Value:       authModeOAuth,
			Label:       "Claude-Subscription-OAuth",
			Description: "Claude Pro/Max Subscription (OAuth 2.0 PKCE)",
			Aliases:     []string{"claude-subscription-oauth", "subscription"},
			OnSelect:    a.handleOAuthLogin,
		}},
		DefaultKeyEnv:    "ANTHROPIC_API_KEY",
		TokenSpec:        tokenSpec,
		CurrentMode:      auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg),
		EffectiveKeyExpr: prov.EffectiveKey(),
	})
}

func (a *anthropicAdapter) handleOAuthLogin(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	proceed, err := auth.PromptKeepOrNewOAuthLogin(ctx, call, cfg, hooks, ui, tokenSpec, PresetName, "Anthropic", "Claude Subscription OAuth Login", "Bestehender Claude-OAuth-Login gefunden", "Neuen Claude-OAuth-Login starten")
	if err != nil || !proceed {
		return err
	}

	sess, err := a.startPKCELogin(cfg)
	if err != nil {
		return fmt.Errorf("Claude-OAuth-Start fehlgeschlagen: %s", termtext.SanitizeTerminalText(err.Error()))
	}
	defer sess.Close()

	safeURL := termtext.SanitizeTerminalText(sess.AuthURL)
	if ui != nil {
		ui.Write(fmt.Sprintf("Claude-OAuth-Anmeldung im Browser öffnen:\n%s\n", safeURL), core.WriteOptions{})
	}

	box := core.NewBox()
	box.Label = "Claude Subscription OAuth Login"
	box.KeysOnly = true
	box.Note = termtext.SanitizeTerminalText("Browser-Login (Esc zum Abbrechen): " + safeURL)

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
		if err := auth.SaveEnvTokens(cfg, tokenSpec, loginTok.AccessToken, loginTok.RefreshToken, auth.ComputeExpiresAt(core.Now(a.Now), loginTok.ExpiresIn)); err != nil {
			return err
		}
		return auth.SaveProviderAuthMode(cfg, PresetName, authModeOAuth, "Anthropic")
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
		return fmt.Errorf("Claude-OAuth-Login fehlgeschlagen: %s", termtext.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return errors.New("Claude-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung")
	}
	return nil
}
