package kimi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// PluginName ist der kanonische Plugin-Name für das gebündelte Kimi-Plugin.
	PluginName = "s0lite/kimi"
	// PresetName ist der Provider-Preset-Schlüssel in der Konfiguration.
	PresetName = "kimi"
	// DefaultURL ist die Standard-Basis-URL der Kimi Chat-API.
	DefaultURL = "https://api.kimi.com/coding/v1"
)

// preset liefert das vorkonfigurierte Kimi-Provider-Preset.
func preset() llm.Provider {
	return llm.Provider{
		Name:        PresetName,
		Title:       "Kimi",
		Description: "Kimi Subscription OAuth & Moonshot API",
		URL:         DefaultURL,
		Key:         "$KIMI_API_KEY",
		HasKey:      true,
		API:         "chat",
	}
}

// kimiAdapter implementiert das Kimi-Provider-Plugin (Preset, Device-Code-OAuth,
// Token-Refresh, Auth-Header und interaktiven /provider-Dialog).
type kimiAdapter struct {
	AuthBaseURL string
	DeviceURL   string
	TokenURL    string
	UsagesURL   string
	UsageTTL    time.Duration
	ClientID    string
	Scopes      []string
	HTTPClient  *http.Client
	Now         func() time.Time
	Sleep       func(context.Context, time.Duration) error
	Config      *core.Config

	authMu     sync.Mutex
	cfgCache   auth.ConfigCache
	usageMu    sync.Mutex
	usageCache map[string]*usageCacheEntry
}

// newAdapter erzeugt einen neuen Kimi-Provider-Adapter.
func newAdapter() *kimiAdapter {
	return &kimiAdapter{}
}

// Plugin liefert das gebündelte Plugin s0lite/kimi für die PluginRegistry.
func Plugin() core.Plugin {
	return newAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *kimiAdapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Kimi",
			Description: "Kimi Chat Provider & OAuth Device Subscription Login (s0lite/kimi)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookCoreConfigLoad, 0, a.onConfigLoad)
			reg.Before(core.HookLLMAuth, 0, a.onLLMAuth)
			reg.Before(core.HookLLMAuthReady, 0, a.onLLMAuthReady)
			reg.After(core.HookLLMComplete, -5, a.onLLMComplete)
			reg.Before(core.HookLLMRateLimits, 0, a.onRateLimits)
			reg.Wrap(core.HookModelChooseProvider, 0, a.wrapChooseProvider)
			reg.Wrap(core.HookInputRun, -100, a.wrapInputRun)
		},
	}
}

func (a *kimiAdapter) onConfigLoad(call *core.Call) error {
	return llm.MergePresetOnConfigLoad(call, a.cfgCache.Remember, preset())
}

func (a *kimiAdapter) onLLMAuth(call *core.Call) error {
	return llm.HandleAuthHook(call, isKimiProviderRequest, func(ctx context.Context, req *http.Request, prov llm.Provider, resolvedKey string) error {
		cfg := a.config()
		toks := auth.ReadEnvTokens(cfg, tokenSpec)
		if auth.IsSubscriptionAuthActive(auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg), resolvedKey, req, toks, isKimiAPIURL, "Authorization") {
			if err := auth.ValidateOAuthTargetURL(req.URL, isKimiAPIURL, "Kimi", "*.kimi.com, *.moonshot.ai oder *.moonshot.cn"); err != nil {
				return err
			}
			accessToken, err := a.ensureFreshToken(ctx, cfg)
			if err != nil {
				return err
			}
			if accessToken == "" {
				return errors.New("nicht bei Kimi angemeldet (keine Kimi-OAuth-Tokens gefunden) – wähle kimi → Kimi-Subscription-OAuth im interaktiven /provider-Dialog zur Anmeldung")
			}
			req.Header.Set("Authorization", "Bearer "+accessToken)
			return nil
		}
		if resolvedKey != "" && req.Header.Get("Authorization") == "" {
			req.Header.Set("Authorization", "Bearer "+resolvedKey)
		}
		return nil
	})
}

func isKimiProvider(prov llm.Provider) bool {
	if strings.EqualFold(strings.TrimSpace(prov.Name), PresetName) {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(prov.URL))
	return err == nil && isKimiDomainURL(u)
}

func (a *kimiAdapter) onLLMAuthReady(call *core.Call) error {
	return llm.HandleAuthReadyHook(
		call,
		isKimiProvider,
		func(prov llm.Provider, client *llm.Client) llm.AuthReadiness {
			return a.checkAuthReady(prov, a.cfgCache.ResolveWithFallback(a.Config, client.EffectiveConfig()))
		},
	)
}

func isKimiProviderRequest(prov llm.Provider, req *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(prov.Name), PresetName) {
		return true
	}
	return req != nil && isKimiDomainURL(req.URL)
}
