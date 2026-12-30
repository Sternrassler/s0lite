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
	return a.startPKCELoginSession(cfg, true)
}

func (a *geminiAdapter) startPKCELoginSession(cfg *core.Config, persist bool) (*auth.PKCELoginSession, error) {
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
			if persist {
				if err := auth.SaveEnvTokens(cfg, tokenSpec, tok.AccessToken, tok.RefreshToken, auth.ComputeExpiresAt(core.Now(a.Now), tok.ExpiresIn)); err != nil {
					return auth.TokenResponse{}, err
				}
			}
			return tok, nil
		},
	})
}

func (a *geminiAdapter) startUltraPKCELogin(cfg *core.Config) (*auth.PKCELoginSession, error) {
	sess, _, err := a.startUltraPKCELoginSession(cfg, true)
	return sess, err
}

func (a *geminiAdapter) startUltraPKCELoginSession(cfg *core.Config, persist bool) (*auth.PKCELoginSession, *auth.TokenSet, error) {
	clientID := a.ultraClientID(cfg)
	if clientID == "" {
		return nil, nil, fmt.Errorf(
			"keine Google-AI-Ultra-OAuth-Client-ID konfiguriert – bitte %s oder %s (und für Desktop-Clients ggf. %s/%s) in .env oder der Umgebung setzen",
			EnvUltraClientID, EnvClientID, EnvUltraClientSecret, EnvClientSecret,
		)
	}
	oidcNonce, err := auth.GenerateOIDCNonce()
	if err != nil {
		return nil, nil, err
	}
	dpopKey, err := auth.GenerateDPoPKey()
	if err != nil {
		return nil, nil, err
	}
	dpopKeySerialized, err := auth.MarshalDPoPKey(dpopKey)
	if err != nil {
		return nil, nil, err
	}
	scopes := a.ultraScopes(cfg)
	captured := &auth.TokenSet{}
	sess, err := auth.StartPKCELogin(auth.PKCELoginOptions{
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
			*captured = tokenSet
			if persist {
				a.authMu.Lock()
				saveErr := a.ultraStore(cfg).Save(ctx, UltraPresetName, tokenSet)
				a.authMu.Unlock()
				if saveErr != nil {
					return auth.TokenResponse{}, saveErr
				}
			}
			return res.Token, nil
		},
	})
	if err != nil {
		return nil, nil, err
	}
	return sess, captured, nil
}

func (a *geminiAdapter) hasExistingLogin(ctx context.Context, cfg *core.Config, isUltra bool) bool {
	if isUltra {
		toks, ok, _, err := a.loadUltraTokens(ctx, cfg)
		return err == nil && ok && (strings.TrimSpace(toks.AccessToken) != "" || strings.TrimSpace(toks.RefreshToken) != "")
	}
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	return toks.AccessToken != "" || toks.RefreshToken != ""
}

func saveGeminiProviderMode(cfg *core.Config, presetName, api, authMode string, dpop bool) error {
	if cfg == nil {
		cfg = core.ResolveConfig(nil, nil)
		if cfg == nil {
			return errors.New("keine Konfiguration zum Speichern des Gemini-Auth-Modus verfügbar")
		}
	}
	return cfg.Save(map[string]any{
		"providers": map[string]any{
			presetName: map[string]any{
				"api": api,
				"extras": map[string]any{
					"auth": authMode,
					"dpop": dpop,
				},
			},
		},
	}, true)
}

func (a *geminiAdapter) wrapInputRun(call *core.Call, next func() error) error {
	return auth.WrapProviderInputRun(call, next, PresetName)
}

func (a *geminiAdapter) wrapChooseProvider(call *core.Call, next func() error) error {
	return auth.WrapChooseProvider(call, next, PresetName, a.Config, &a.cfgCache, a.handleChooseProvider)
}

func (a *geminiAdapter) handleChooseProvider(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)
	ultraActive := isUltraMode(prov)
	if err := auth.HandleChooseAuthMode(ctx, call, cfg, hooks, ui, auth.ChooseAuthModeSpec{
		PresetName:    PresetName,
		ProviderLabel: "Gemini",
		DialogLabel:   "Gemini Auth",
		DialogNote:    "Authentifizierungsmethode für Google Gemini wählen",
		APIKeyDesc:    "Gemini API-Key ($GEMINI_API_KEY)",
		OAuthChoices: []auth.OAuthModeChoice{
			{
				Value:       authModeOAuth,
				Label:       "Standard-Google-OAuth",
				Description: "Google Gemini OAuth (OAuth 2.0 PKCE, Speicherung in .env)",
				Aliases:     []string{"standard-google-oauth", "google-oauth", "gemini-oauth"},
				Current: func(curMode string) bool {
					return curMode == authModeOAuth && !ultraActive
				},
				OnSelect: func(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
					return a.runGeminiOAuthFlow(ctx, call, cfg, hooks, ui, false, true)
				},
			},
			{
				Value:       authModeUltra,
				Label:       "Google AI Ultra Subscription",
				Description: "Google AI Ultra Subscription (PKCE + DPoP + ID-Token, Speicherung in google-ai-ultra.json)",
				Aliases:     []string{"google-ai-ultra", "ai-ultra", "ultra", "google-ai-ultra-subscription"},
				Current: func(curMode string) bool {
					return curMode == authModeOAuth && ultraActive
				},
				OnSelect: func(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
					return a.runGeminiOAuthFlow(ctx, call, cfg, hooks, ui, true, true)
				},
			},
		},
		DefaultKeyEnv:    "GEMINI_API_KEY",
		TokenSpec:        tokenSpec,
		CurrentMode:      auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg),
		EffectiveKeyExpr: prov.EffectiveKey(),
	}); err != nil {
		return err
	}
	if chosen, _ := call.Result.(string); !strings.EqualFold(strings.TrimSpace(chosen), PresetName) {
		return nil
	}
	if auth.EffectiveAuthMode(PresetName, nil, cfg) == authModeAPIKey {
		return saveGeminiProviderMode(cfg, PresetName, PresetName, authModeAPIKey, false)
	}
	return nil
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

	return a.runGeminiOAuthFlow(ctx, call, cfg, hooks, ui, isUltra, false)
}

func (a *geminiAdapter) promptKeepOrNewLogin(
	ctx context.Context,
	call *core.Call,
	cfg *core.Config,
	hooks *core.HookRegistry,
	ui *core.UI,
	isUltra bool,
	dialogLabel, existingNote, newDesc string,
) (proceed bool, cancelled bool, err error) {
	if !a.hasExistingLogin(ctx, cfg, isUltra) {
		return true, false, nil
	}
	choiceBox := core.NewBox()
	choiceBox.Label = dialogLabel
	choiceBox.Note = termtext.SanitizeTerminalText(existingNote)
	choiceBox.Choices = []core.Choice{
		{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
		{Value: "new", Label: "new", Description: newDesc},
	}
	act, dlgCancelled, dlgErr := core.RunDialog(ctx, hooks, ui, choiceBox)
	if dlgErr != nil {
		return false, false, dlgErr
	}
	if dlgCancelled {
		call.SetResult("")
		return false, true, nil
	}
	switch strings.ToLower(strings.TrimSpace(act)) {
	case "", "keep", "use":
		return false, false, nil
	default:
		return true, false, nil
	}
}

func (a *geminiAdapter) runPKCELoginDialog(
	ctx context.Context,
	call *core.Call,
	hooks *core.HookRegistry,
	ui *core.UI,
	sess *auth.PKCELoginSession,
	dialogLabel, errPrefix string,
) (auth.TokenResponse, bool, error) {
	defer sess.Close()

	safeURL := termtext.SanitizeTerminalText(sess.AuthURL)
	if ui != nil {
		ui.Write(fmt.Sprintf("%s-Anmeldung im Browser öffnen:\n%s\n", errPrefix, safeURL), core.WriteOptions{})
	}

	box := core.NewBox()
	box.Label = dialogLabel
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
		return auth.TokenResponse{}, false, nil
	}
	if loginOK {
		return loginTok, true, nil
	}
	if dlgErr != nil && !errors.Is(dlgErr, context.Canceled) && !errors.Is(dlgErr, context.DeadlineExceeded) {
		return auth.TokenResponse{}, false, dlgErr
	}
	if loginErr != nil {
		if errors.Is(loginErr, context.Canceled) && ctx.Err() == nil {
			call.SetResult("")
			return auth.TokenResponse{}, false, nil
		}
		if errors.Is(loginErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return auth.TokenResponse{}, false, fmt.Errorf("%s-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung", errPrefix)
		}
		return auth.TokenResponse{}, false, fmt.Errorf("%s-Login fehlgeschlagen: %s", errPrefix, termtext.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return auth.TokenResponse{}, false, fmt.Errorf("%s-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung", errPrefix)
	}
	return auth.TokenResponse{}, false, nil
}

func (a *geminiAdapter) runGeminiOAuthFlow(
	ctx context.Context,
	call *core.Call,
	cfg *core.Config,
	hooks *core.HookRegistry,
	ui *core.UI,
	isUltra, saveProviderMode bool,
) error {
	dialogLabel := "Google Gemini OAuth Login"
	existingNote := "Bestehender Google-OAuth-Login gefunden"
	newDesc := "Neuen Google-OAuth-Login starten"
	errPrefix := "Google-OAuth"
	targetAPI := PresetName
	if isUltra {
		dialogLabel = "Google AI Ultra OAuth Login"
		existingNote = "Bestehender Google-AI-Ultra-Login gefunden"
		newDesc = "Neuen Google-AI-Ultra-OAuth-Login starten"
		errPrefix = "Google-AI-Ultra-OAuth"
		targetAPI = InteractionsAPI
	}

	proceed, cancelled, err := a.promptKeepOrNewLogin(ctx, call, cfg, hooks, ui, isUltra, dialogLabel, existingNote, newDesc)
	if err != nil || cancelled {
		return err
	}
	if !proceed {
		if saveProviderMode {
			return saveGeminiProviderMode(cfg, PresetName, targetAPI, authModeOAuth, isUltra)
		}
		return nil
	}

	var (
		sess        *auth.PKCELoginSession
		ultraTokPtr *auth.TokenSet
	)
	if isUltra {
		sess, ultraTokPtr, err = a.startUltraPKCELoginSession(cfg, false)
	} else {
		sess, err = a.startPKCELoginSession(cfg, false)
	}
	if err != nil {
		return fmt.Errorf("%s-Start fehlgeschlagen: %s", errPrefix, termtext.SanitizeTerminalText(err.Error()))
	}

	loginTok, ok, err := a.runPKCELoginDialog(ctx, call, hooks, ui, sess, dialogLabel, errPrefix)
	if err != nil || !ok {
		return err
	}

	if isUltra {
		a.authMu.Lock()
		saveErr := a.ultraStore(cfg).Save(ctx, UltraPresetName, *ultraTokPtr)
		a.authMu.Unlock()
		if saveErr != nil {
			return saveErr
		}
	} else {
		if err := auth.SaveEnvTokens(cfg, tokenSpec, loginTok.AccessToken, loginTok.RefreshToken, auth.ComputeExpiresAt(core.Now(a.Now), loginTok.ExpiresIn)); err != nil {
			return err
		}
	}

	if saveProviderMode {
		return saveGeminiProviderMode(cfg, PresetName, targetAPI, authModeOAuth, isUltra)
	}
	return nil
}
