package gemini

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/termtext"
)

func (a *geminiAdapter) startPKCELogin(cfg *core.Config) (*auth.PKCELoginSession, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return nil, fmt.Errorf(
			"keine Google-OAuth-Client-ID konfiguriert – bitte %s (und für Desktop-Clients ggf. %s) in .env oder der Umgebung setzen",
			EnvClientID, EnvClientSecret,
		)
	}
	return auth.StartPKCELogin(auth.PKCELoginOptions{
		BaseAuthURL: a.authURL(),
		ClientID:    clientID,
		Scopes:      a.scopes(cfg),
		ExtraAuthParams: map[string]string{
			"access_type": "offline",
			"prompt":      "consent",
		},
		RedirectHost:       "127.0.0.1",
		ValidateHostHeader: true,
		Exchange: func(ctx context.Context, code, _ string, redirectURI, verifier string) (auth.TokenResponse, error) {
			tok, err := a.exchangeAuthCode(ctx, cfg, code, redirectURI, verifier)
			if err != nil {
				return auth.TokenResponse{}, err
			}
			if err := auth.SaveEnvTokens(cfg, tokenSpec, tok.AccessToken, tok.RefreshToken, auth.ComputeExpiresAt(core.Now(a.Now), tok.ExpiresIn)); err != nil {
				return auth.TokenResponse{}, err
			}
			return tok, nil
		},
	})
}

func (a *geminiAdapter) startUltraPKCELogin(cfg *core.Config) (*auth.PKCELoginSession, error) {
	clientID := a.ultraClientID(cfg)
	if clientID == "" {
		return nil, fmt.Errorf(
			"keine Google-AI-Ultra-OAuth-Client-ID konfiguriert – bitte %s oder %s (und für Desktop-Clients ggf. %s/%s) in .env oder der Umgebung setzen",
			EnvUltraClientID, EnvClientID, EnvUltraClientSecret, EnvClientSecret,
		)
	}
	oidcNonce, err := auth.GenerateOIDCNonce()
	if err != nil {
		return nil, err
	}
	dpopKey, err := auth.GenerateDPoPKey()
	if err != nil {
		return nil, err
	}
	dpopKeySerialized, err := auth.MarshalDPoPKey(dpopKey)
	if err != nil {
		return nil, err
	}
	scopes := a.ultraScopes(cfg)
	return auth.StartPKCELogin(auth.PKCELoginOptions{
		BaseAuthURL: a.authURL(),
		ClientID:    clientID,
		Scopes:      scopes,
		ExtraAuthParams: map[string]string{
			"access_type": "offline",
			"prompt":      "consent",
			"nonce":       oidcNonce,
		},
		RedirectHost:       "127.0.0.1",
		ValidateHostHeader: true,
		Exchange: func(ctx context.Context, code, _ string, redirectURI, verifier string) (auth.TokenResponse, error) {
			res, err := a.exchangeUltraAuthCode(ctx, cfg, code, redirectURI, verifier, oidcNonce, dpopKey)
			if err != nil {
				return auth.TokenResponse{}, err
			}
			savedScopes := scopes
			if fields := strings.Fields(res.Token.Scope); len(fields) > 0 {
				savedScopes = fields
			}
			tokenSet := auth.TokenSet{
				AccessToken:  strings.TrimSpace(res.Token.AccessToken),
				RefreshToken: strings.TrimSpace(res.Token.RefreshToken),
				TokenType:    strings.TrimSpace(res.Token.TokenType),
				ExpiresAt:    auth.ComputeExpiresAt(core.Now(a.Now), res.Token.ExpiresIn),
				Scopes:       savedScopes,
				DPoPKey:      dpopKeySerialized,
				DPoPNonce:    strings.TrimSpace(res.Nonce),
			}
			a.authMu.Lock()
			saveErr := a.ultraStore(cfg).Save(ctx, UltraPresetName, tokenSet)
			a.authMu.Unlock()
			if saveErr != nil {
				return auth.TokenResponse{}, saveErr
			}
			return res.Token, nil
		},
	})
}

func (a *geminiAdapter) hasExistingLogin(ctx context.Context, cfg *core.Config, isUltra bool) bool {
	if isUltra {
		toks, ok, _, err := a.loadUltraTokens(ctx, cfg)
		return err == nil && ok && (strings.TrimSpace(toks.AccessToken) != "" || strings.TrimSpace(toks.RefreshToken) != "")
	}
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	return toks.AccessToken != "" || toks.RefreshToken != ""
}

func (a *geminiAdapter) onChooseProvider(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	chosen := strings.TrimSpace(fmt.Sprint(call.Result))
	if call.Result == nil {
		chosen = ""
	}
	isUltra := chosen == UltraPresetName
	if chosen != OAuthPresetName && !isUltra {
		return nil
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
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
	switch {
	case a.Config != nil:
		cfg = a.Config
	case cfg != nil:
		a.cfgCache.Remember(cfg)
	default:
		cfg = a.config()
	}
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	ui = core.ResolveUI(ui)

	if !core.Asking(ctx, hooks, ui) {
		return nil
	}

	if isUltra {
		prov, ok := llm.ProviderFromConfig(cfg, chosen)
		if !ok || !isUltraMode(prov) || explicitGeminiAuthMode(prov, cfg) == "api-key" {
			return nil
		}
	}

	dialogLabel := "Google Gemini OAuth Login"
	existingNote := "Bestehender Google-OAuth-Login gefunden"
	newDesc := "Neuen Google-OAuth-Login starten"
	errPrefix := "Google-OAuth"
	if isUltra {
		dialogLabel = "Google AI Ultra OAuth Login"
		existingNote = "Bestehender Google-AI-Ultra-Login gefunden"
		newDesc = "Neuen Google-AI-Ultra-OAuth-Login starten"
		errPrefix = "Google-AI-Ultra-OAuth"
	}

	if a.hasExistingLogin(ctx, cfg, isUltra) {
		choiceBox := core.NewBox()
		choiceBox.Label = dialogLabel
		choiceBox.Note = termtext.SanitizeTerminalText(existingNote)
		choiceBox.Choices = []core.Choice{
			{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
			{Value: "new", Label: "new", Description: newDesc},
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
			return nil
		}
	}

	var (
		sess *auth.PKCELoginSession
		err  error
	)
	if isUltra {
		sess, err = a.startUltraPKCELogin(cfg)
	} else {
		sess, err = a.startPKCELogin(cfg)
	}
	if err != nil {
		return fmt.Errorf("%s-Start fehlgeschlagen: %s", errPrefix, termtext.SanitizeTerminalText(err.Error()))
	}
	defer sess.Close()

	safeURL := termtext.SanitizeTerminalText(sess.AuthURL)
	if ui != nil {
		ui.Write(fmt.Sprintf("%s-Anmeldung im Browser öffnen:\n%s\n", errPrefix, safeURL), core.WriteOptions{})
	}

	box := core.NewBox()
	box.Label = dialogLabel
	box.KeysOnly = true
	box.Note = termtext.SanitizeTerminalText("Browser-Login (Esc zum Abbrechen): " + safeURL)

	loginCtx, loginCancel := context.WithTimeout(ctx, LoginTimeout)
	defer loginCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	loginDone := make(chan struct{})
	var (
		loginOK  bool
		loginErr error
	)
	go func() {
		defer close(loginDone)
		if _, err := sess.WaitAndExchange(loginCtx); err != nil {
			loginErr = err
			dialogCancel()
			return
		}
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
		return nil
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
			return fmt.Errorf("%s-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung", errPrefix)
		}
		return fmt.Errorf("%s-Login fehlgeschlagen: %s", errPrefix, termtext.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return fmt.Errorf("%s-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung", errPrefix)
	}
	return nil
}
