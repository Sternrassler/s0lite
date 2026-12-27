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

func init() {
	llm.Presets.Register(Preset())
}

// Preset liefert das vorkonfigurierte Kimi-Provider-Preset.
func Preset() llm.Provider {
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

// Adapter implementiert das Kimi-Provider-Plugin (Preset, Device-Code-OAuth,
// Token-Refresh, Auth-Header und interaktiven /provider-Dialog).
type Adapter struct {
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

	authMu      sync.Mutex
	cfgMu       sync.RWMutex
	observedCfg *core.Config
	usageMu     sync.Mutex
	usageCache  map[string]*usageCacheEntry
}

// NewAdapter erzeugt einen neuen Kimi-Provider-Adapter.
func NewAdapter() *Adapter {
	return &Adapter{}
}

// Plugin liefert das gebündelte Plugin s0lite/kimi für die PluginRegistry.
func Plugin() core.Plugin {
	return NewAdapter().Plugin()
}

// Plugin liefert das gebündelte core.Plugin für diesen Adapter.
func (a *Adapter) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Kimi",
			Description: "Kimi Chat Provider & OAuth Device Subscription Login (s0lite/kimi)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			llm.Presets.Register(Preset())
			reg.After("core.config.load", 0, a.onConfigLoad)
			reg.Before("llm.auth", 0, a.onLLMAuth)
			reg.Before("llm.auth_ready", 0, a.onLLMAuthReady)
			reg.After("llm.complete", -5, a.onLLMComplete)
			reg.Before("llm.rate_limits", 0, a.onRateLimits)
			reg.Wrap("model.choose_provider", 0, a.wrapChooseProvider)
			reg.Wrap("input.run", -100, a.wrapInputRun)
		},
	}
}

func (a *Adapter) onConfigLoad(call *core.Call) error {
	if call == nil {
		return nil
	}
	if len(call.Args) > 0 {
		if cfg, ok := call.Args[0].(*core.Config); ok && cfg != nil {
			a.rememberConfig(cfg)
		}
	}
	m, _ := call.Result.(map[string]any)
	call.Result = llm.MergeProviderPreset(m, Preset())
	return nil
}

func (a *Adapter) onLLMAuth(call *core.Call) error {
	if call == nil || len(call.Args) < 2 {
		return nil
	}
	req, ok := call.Args[0].(*http.Request)
	if !ok || req == nil {
		return nil
	}
	prov, ok := call.Args[1].(llm.Provider)
	if !ok || !isKimiProviderRequest(prov, req) {
		return nil
	}

	var resolvedKey string
	if len(call.Args) > 2 {
		resolvedKey, _ = call.Args[2].(string)
	}

	cfg := a.config()
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	if isSubscriptionAuthActive(prov, cfg, req, resolvedKey, toks) {
		if err := validateOAuthTargetURL(req.URL); err != nil {
			return err
		}
		ctx := call.Context
		if ctx == nil {
			ctx = context.Background()
		}
		accessToken, err := a.ensureFreshToken(ctx, cfg)
		if err != nil {
			return err
		}
		if accessToken == "" {
			return errors.New("nicht bei Kimi angemeldet (keine Kimi-OAuth-Tokens gefunden) – wähle kimi → Kimi-Subscription-OAuth im interaktiven /provider-Dialog zur Anmeldung")
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		call.SetResult(req)
		return nil
	}

	if resolvedKey != "" && req.Header.Get("Authorization") == "" {
		req.Header.Set("Authorization", "Bearer "+resolvedKey)
	}
	call.SetResult(req)
	return nil
}

func isKimiProvider(prov llm.Provider) bool {
	if strings.EqualFold(strings.TrimSpace(prov.Name), PresetName) {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(prov.URL))
	return err == nil && isKimiDomainURL(u)
}

func (a *Adapter) onLLMAuthReady(call *core.Call) error {
	if call == nil || len(call.Args) < 1 {
		return nil
	}
	var handled *bool
	if len(call.Args) > 1 {
		handled, _ = call.Args[1].(*bool)
	}
	if handled != nil && *handled {
		return nil
	}
	prov, ok := call.Args[0].(llm.Provider)
	if !ok || !isKimiProvider(prov) {
		return nil
	}
	var out *llm.AuthReadiness
	if len(call.Args) > 2 {
		out, _ = call.Args[2].(*llm.AuthReadiness)
	}
	var client *llm.Client
	if len(call.Args) > 3 {
		client, _ = call.Args[3].(*llm.Client)
	}

	res := a.checkAuthReady(prov, a.resolveEffectiveConfig(client))
	if handled != nil {
		*handled = true
	}
	if out != nil {
		*out = res
	}
	call.SetResult(res)
	return nil
}

func isKimiProviderRequest(prov llm.Provider, req *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(prov.Name), PresetName) {
		return true
	}
	return req != nil && isKimiDomainURL(req.URL)
}
