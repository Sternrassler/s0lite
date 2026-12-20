package extensions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// ModelExtension verwaltet die aktive Provider-/Modellauswahl und stellt
// /provider sowie /model inklusive erweiterbarer ChooseProvider/ChooseModel-Hooks bereit.
type ModelExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Client *llm.Client
	UI     *core.UI

	// Optionale Callbacks für interaktive Auswahldialoge (#7), falls nicht über Hooks gebunden.
	ChooseProviderFunc func(ctx context.Context, providers []llm.Provider) (string, error)
	ChooseModelFunc    func(ctx context.Context, provider llm.Provider, models []string) (string, error)
}

// NewModelExtension erzeugt eine konfigurierte ModelExtension.
func NewModelExtension(cfg *core.Config, hooks *core.HookRegistry, client *llm.Client, ui *core.UI) *ModelExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &ModelExtension{
		Config: cfg,
		Hooks:  hooks,
		Client: client,
		UI:     ui,
	}
}

func (m *ModelExtension) hooks() *core.HookRegistry {
	if m != nil && m.Hooks != nil {
		return m.Hooks
	}
	return core.Hooks
}

func (m *ModelExtension) ui() *core.UI {
	if m != nil && m.UI != nil {
		return m.UI
	}
	return core.DefaultUI
}

func (m *ModelExtension) config() *core.Config {
	if m != nil && m.Config != nil {
		return m.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (m *ModelExtension) client() *llm.Client {
	if m != nil && m.Client != nil {
		return m.Client
	}
	return llm.DefaultClient
}

// ActiveSelection liest den aktuell konfigurierten Provider-Namen und die Modell-ID.
func (m *ModelExtension) ActiveSelection() (providerName, modelID string) {
	cfg := m.config()
	if cfg == nil {
		return "", ""
	}
	if v, ok := cfg.Get("provider"); ok {
		if s, ok := v.(string); ok {
			providerName = strings.TrimSpace(s)
		}
	}
	if v, ok := cfg.Get("model"); ok {
		switch val := v.(type) {
		case string:
			modelID = strings.TrimSpace(val)
		case map[string]any:
			if name, ok := val["name"].(string); ok {
				modelID = strings.TrimSpace(name)
			}
		}
	}
	if modelID == "" && providerName != "" {
		if v, ok := cfg.Get("providers", providerName, "model"); ok {
			if s, ok := v.(string); ok {
				modelID = strings.TrimSpace(s)
			}
		}
	}
	return providerName, modelID
}

// Current ermittelt den aktuellen Provider, das Modell und den zusammengeführten Body
// über den Hook llm.current.
func (m *ModelExtension) Current(ctx context.Context) (llm.Current, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provName, modelID := m.ActiveSelection()
	var prov llm.Provider
	if provName != "" {
		if loaded, ok := llm.ProviderFromConfig(m.config(), provName); ok {
			prov = loaded
		} else {
			prov = llm.Provider{Name: provName}
			prov.Normalize()
		}
	}
	initial := llm.Current{
		Provider: prov,
		Model:    modelID,
	}
	res, err := m.hooks().InvokeContext(ctx, "llm.current", func(_ context.Context, _ *core.Call) (any, error) {
		return initial, nil
	}, initial)
	if err != nil {
		return llm.Current{}, err
	}
	switch cur := res.(type) {
	case llm.Current:
		return cur, nil
	case *llm.Current:
		if cur != nil {
			return *cur, nil
		}
	}
	return initial, nil
}

func (m *ModelExtension) onLLMCurrent(call *core.Call) error {
	if call == nil {
		return nil
	}
	provName, modelID := m.ActiveSelection()
	if provName == "" && modelID == "" {
		return nil
	}

	var cur llm.Current
	switch existing := call.Result.(type) {
	case llm.Current:
		cur = existing
	case *llm.Current:
		if existing != nil {
			cur = *existing
		}
	default:
		if len(call.Args) > 0 {
			if passed, ok := call.Args[0].(llm.Current); ok {
				cur = passed
			}
		}
	}

	if cur.Provider.Name == "" && cur.Provider.URL == "" && provName != "" {
		if loaded, ok := llm.ProviderFromConfig(m.config(), provName); ok {
			cur.Provider = loaded
		} else {
			cur.Provider = llm.Provider{Name: provName}
			cur.Provider.Normalize()
		}
	}
	if cur.Model == "" && modelID != "" {
		cur.Model = modelID
	}

	if _, isPtr := call.Result.(*llm.Current); isPtr {
		call.SetResult(&cur)
	} else {
		call.SetResult(cur)
	}
	return nil
}

// ResolveProviderKey löst input exakt oder case-insensitiv gegen cfg.Providers() auf.
func ResolveProviderKey(cfg *core.Config, input string) (string, llm.Provider, bool) {
	return resolveProviderKey(cfg, input)
}

func resolveProviderKey(cfg *core.Config, input string) (string, llm.Provider, bool) {
	if cfg == nil {
		return "", llm.Provider{}, false
	}
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", llm.Provider{}, false
	}
	if p, ok := llm.ProviderFromConfig(cfg, trimmed); ok {
		return trimmed, p, true
	}
	for name := range cfg.Providers() {
		if strings.EqualFold(name, trimmed) {
			p, ok := llm.ProviderFromConfig(cfg, name)
			return name, p, ok
		}
	}
	return "", llm.Provider{}, false
}

// ChooseProvider ruft den erweiterbaren Hook model.choose_provider (bzw. ChooseProviderFunc
// oder den interaktiven Provider-Dialog) auf und gibt "" zurück, wenn abgebrochen wurde
// oder kein interaktiver Dialog aktiv ist.
func (m *ModelExtension) ChooseProvider(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.config()
	providers := llm.ListProviders(cfg)
	activeProv, _ := m.ActiveSelection()
	ui := m.ui()
	hooks := m.hooks()
	res, err := hooks.InvokeContext(ctx, "model.choose_provider", func(callCtx context.Context, _ *core.Call) (any, error) {
		if m.ChooseProviderFunc != nil {
			return m.ChooseProviderFunc(callCtx, providers)
		}
		if len(providers) == 0 || !asking(callCtx, hooks, ui) {
			return "", nil
		}
		return m.runProviderDialog(callCtx, cfg, ui, activeProv, providers)
	}, providers, cfg, hooks, ui)
	if err != nil {
		return "", err
	}
	if chosen, ok := res.(string); ok {
		return strings.TrimSpace(chosen), nil
	}
	return "", nil
}

// ChooseModel ruft den erweiterbaren Hook model.choose_model (bzw. ChooseModelFunc)
// zur Modell-Auswahl auf und gibt "" zurück, wenn kein interaktiver Dialog registriert ist.
func (m *ModelExtension) ChooseModel(ctx context.Context, providerName string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := m.config()
	_, prov, ok := resolveProviderKey(cfg, providerName)
	if !ok {
		return "", fmt.Errorf("unbekannter Provider %q", providerName)
	}
	res, err := m.hooks().InvokeContext(ctx, "model.choose_model", func(callCtx context.Context, _ *core.Call) (any, error) {
		if m.ChooseModelFunc == nil {
			return "", nil
		}
		var ids []string
		if strings.TrimSpace(prov.URL) != "" {
			var fetchErr error
			ids, fetchErr = m.client().Models(callCtx, prov)
			if fetchErr != nil {
				return "", fetchErr
			}
		}
		return m.ChooseModelFunc(callCtx, prov, ids)
	}, prov, m.client())
	if err != nil {
		return "", err
	}
	if chosen, ok := res.(string); ok {
		return strings.TrimSpace(chosen), nil
	}
	return "", nil
}

func (m *ModelExtension) setProvider(name string) (string, error) {
	cfg := m.config()
	if cfg == nil {
		return "", errors.New("keine Konfiguration verfügbar")
	}
	canonical, _, ok := resolveProviderKey(cfg, name)
	if !ok {
		var avail []string
		for _, p := range llm.ListProviders(cfg) {
			avail = append(avail, p.Name)
		}
		if len(avail) == 0 {
			return "", fmt.Errorf("unbekannter Provider %q", name)
		}
		return "", fmt.Errorf("unbekannter Provider %q (verfügbar: %s)", name, strings.Join(avail, ", "))
	}
	if err := cfg.Save(map[string]any{"provider": canonical}, true); err != nil {
		return "", err
	}
	return canonical, nil
}

func (m *ModelExtension) setModel(id string) error {
	cfg := m.config()
	if cfg == nil {
		return errors.New("keine Konfiguration verfügbar")
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return errors.New("Modell-ID darf nicht leer sein")
	}
	return cfg.Save(map[string]any{"model": trimmed}, true)
}

func commandFieldArgs(ctx context.Context, args string) []string {
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		return raw
	}
	return splitCommandTokens(args)
}

func splitCommandTokens(input string) []string {
	var tokens []string
	var cur strings.Builder
	var quote rune
	escaped := false
	inToken := false

	for _, r := range input {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inToken = true
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			inToken = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			inToken = true
			continue
		}
		if r == '"' || r == '\'' {
			quote = r
			inToken = true
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteRune(r)
		inToken = true
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func (m *ModelExtension) runProviderCommand(ctx context.Context, args string) (int, error) {
	cfg := m.config()
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	fields := commandFieldArgs(ctx, args)
	ui := m.ui()

	if len(fields) > 0 {
		target := strings.TrimSpace(fields[0])
		canonical, err := m.setProvider(target)
		if err != nil {
			return 1, err
		}
		ui.Write(fmt.Sprintf("Provider: %s\n", canonical), core.WriteOptions{})
		return 0, nil
	}

	isInteractive := asking(ctx, m.hooks(), ui)
	chosen, err := m.ChooseProvider(ctx)
	if err != nil {
		return 1, err
	}
	if chosen != "" {
		canonical, err := m.setProvider(chosen)
		if err != nil {
			return 1, err
		}
		ui.Write(fmt.Sprintf("Provider: %s\n", canonical), core.WriteOptions{})
		return 0, nil
	}

	activeProv, _ := m.ActiveSelection()
	providers := llm.ListProviders(cfg)
	if len(providers) == 0 {
		ui.Write("Keine Provider konfiguriert.\n", core.WriteOptions{})
		return 0, nil
	}

	if isInteractive {
		return 0, nil
	}

	for _, p := range providers {
		marker := "  "
		if p.Name == activeProv {
			marker = "* "
		}
		label := p.Name
		if p.Title != "" && p.Title != p.Name {
			label = fmt.Sprintf("%s (%s)", p.Name, p.Title)
		}
		ui.Write(fmt.Sprintf("%s%s\n", marker, label), core.WriteOptions{})
	}
	return 0, nil
}

func displayKeyExpr(keyExpr string) string {
	if strings.HasPrefix(keyExpr, "$") {
		return keyExpr
	}
	return "configured"
}

func (m *ModelExtension) runProviderDialog(ctx context.Context, cfg *core.Config, ui *core.UI, activeProv string, providers []llm.Provider) (string, error) {
	choices := make([]Choice, len(providers))
	for idx, p := range providers {
		lbl := p.Name
		if p.Title != "" && p.Title != p.Name {
			lbl = fmt.Sprintf("%s (%s)", p.Name, p.Title)
		}
		choices[idx] = Choice{
			Value:       p.Name,
			Label:       lbl,
			Description: p.Description,
			Current:     p.Name == activeProv,
		}
	}
	box := NewBox()
	box.Label = "Provider"
	box.Choices = choices

	selected, cancelled, err := runDialog(ctx, m.hooks(), ui, box)
	if err != nil {
		return "", err
	}
	if cancelled || strings.TrimSpace(selected) == "" {
		return "", nil
	}

	_, prov, ok := resolveProviderKey(cfg, selected)
	if !ok {
		return "", fmt.Errorf("unbekannter Provider %q", selected)
	}

	for _, field := range prov.Ask {
		curVal := ""
		if field == "url" {
			curVal = prov.URL
		} else if v, exists := cfg.Get("providers", prov.Name, field); exists && v != nil {
			curVal = fmt.Sprint(v)
		}
		askBox := NewBox()
		askBox.Label = fmt.Sprintf("%s %s", prov.Name, field)
		askBox.Text = curVal
		askBox.Pos = utf8.RuneCountInString(curVal)
		askBox.AllowEmpty = true

		val, askCancelled, askErr := runDialog(ctx, m.hooks(), ui, askBox)
		if askErr != nil {
			return "", askErr
		}
		if askCancelled {
			return "", nil
		}
		patch := map[string]any{
			"providers": map[string]any{
				prov.Name: map[string]any{
					field: val,
				},
			},
		}
		if err := cfg.Save(patch, true); err != nil {
			return "", err
		}
		if field == "url" {
			prov.URL = val
		}
	}

	keyExpr := prov.EffectiveKey()
	if keyExpr != "" {
		keyDisplay := displayKeyExpr(keyExpr)
		resolved := keyExpr
		envName := strings.TrimPrefix(llm.DefaultKeyEnv(prov.Name), "$")
		if strings.HasPrefix(keyExpr, "$") {
			resolved = core.Resolve(keyExpr)
			envName = keyExpr[1:]
		}
		if resolved != "" {
			actBox := NewBox()
			actBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
			actBox.Choices = []Choice{
				{Value: "use", Label: "use", Description: fmt.Sprintf("Use existing key (%s)", keyDisplay)},
				{Value: "change", Label: "change", Description: "Enter a new API key"},
			}
			act, actCancelled, actErr := runDialog(ctx, m.hooks(), ui, actBox)
			if actErr != nil {
				return "", actErr
			}
			if actCancelled {
				return "", nil
			}
			if act == "change" {
				secBox := NewBox()
				secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
				secBox.Secret = true
				newKey, secCancelled, secErr := runDialog(ctx, m.hooks(), ui, secBox)
				if secErr != nil {
					return "", secErr
				}
				if secCancelled {
					return "", nil
				}
				if strings.TrimSpace(newKey) != "" {
					if err := cfg.SetEnv(envName, newKey); err != nil {
						return "", err
					}
					if !strings.HasPrefix(keyExpr, "$") {
						_ = cfg.Save(map[string]any{"providers": map[string]any{prov.Name: map[string]any{"key": "$" + envName}}}, true)
					}
				}
			}
		} else {
			secBox := NewBox()
			secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
			secBox.Secret = true
			secBox.AllowEmpty = prov.Name == "custom"
			newKey, secCancelled, secErr := runDialog(ctx, m.hooks(), ui, secBox)
			if secErr != nil {
				return "", secErr
			}
			if secCancelled {
				return "", nil
			}
			if strings.TrimSpace(newKey) != "" {
				if err := cfg.SetEnv(envName, newKey); err != nil {
					return "", err
				}
			}
		}
	}

	return prov.Name, nil
}

func (m *ModelExtension) runModelCommand(ctx context.Context, args string) (int, error) {
	cfg := m.config()
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	fields := commandFieldArgs(ctx, args)
	ui := m.ui()

	if len(fields) > 0 {
		id := strings.TrimSpace(fields[0])
		if err := m.setModel(id); err != nil {
			return 1, err
		}
		ui.Write(fmt.Sprintf("Model: %s\n", id), core.WriteOptions{})
		return 0, nil
	}

	activeProv, activeModel := m.ActiveSelection()
	if activeProv == "" {
		return 1, errors.New("kein Provider ausgewählt (nutze /provider <name>)")
	}
	_, prov, ok := resolveProviderKey(cfg, activeProv)
	if !ok {
		return 1, fmt.Errorf("konfigurierter Provider %q nicht gefunden", activeProv)
	}

	chosen, err := m.ChooseModel(ctx, activeProv)
	if err != nil {
		return 1, err
	}
	if chosen != "" {
		if err := m.setModel(chosen); err != nil {
			return 1, err
		}
		ui.Write(fmt.Sprintf("Model: %s\n", chosen), core.WriteOptions{})
		return 0, nil
	}

	if asking(ctx, m.hooks(), ui) {
		return m.runModelDialog(ctx, ui, prov, activeModel)
	}

	if strings.TrimSpace(prov.URL) == "" {
		if activeModel != "" {
			ui.Write(fmt.Sprintf("Model: %s\n", activeModel), core.WriteOptions{})
			return 0, nil
		}
		return 1, fmt.Errorf("Provider %q hat keine URL für /models konfiguriert", activeProv)
	}

	models, err := m.client().Models(ctx, prov)
	if err != nil {
		return 1, err
	}
	if len(models) == 0 {
		ui.Write("Keine Modelle verfügbar.\n", core.WriteOptions{})
		return 0, nil
	}
	slices.Sort(models)
	for _, id := range models {
		marker := "  "
		if id == activeModel {
			marker = "* "
		}
		ui.Write(fmt.Sprintf("%s%s\n", marker, id), core.WriteOptions{})
	}
	return 0, nil
}

func (m *ModelExtension) runModelDialog(ctx context.Context, ui *core.UI, prov llm.Provider, activeModel string) (int, error) {
	box := NewBox()
	box.Label = fmt.Sprintf("Model (%s)", prov.Name)
	box.FreeInput = true

	var fetchCancel context.CancelFunc = func() {}
	if strings.TrimSpace(prov.URL) != "" {
		box.Note = "Loading models..."
		var fetchCtx context.Context
		fetchCtx, fetchCancel = context.WithCancel(ctx)
		go func() {
			ids, fetchErr := m.client().Models(fetchCtx, prov)
			if fetchCtx.Err() != nil {
				return
			}
			if fetchErr != nil {
				box.SetUpdate(nil, fmt.Sprintf("Modelle konnten nicht geladen werden: %s – Modell-ID manuell eingeben", fetchErr.Error()))
				return
			}
			slices.Sort(ids)
			choices := make([]Choice, len(ids))
			for idx, id := range ids {
				choices[idx] = Choice{
					Value:   id,
					Label:   id,
					Current: id == activeModel,
				}
			}
			box.SetUpdate(choices, "")
		}()
	}
	defer fetchCancel()

	selected, cancelled, err := runDialog(ctx, m.hooks(), ui, box)
	if err != nil {
		return 1, err
	}
	if cancelled || strings.TrimSpace(selected) == "" {
		return 0, nil
	}
	chosen := strings.TrimSpace(selected)
	if err := m.setModel(chosen); err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Model: %s\n", chosen), core.WriteOptions{})
	return 0, nil
}

func (m *ModelExtension) providerCommand() core.Command {
	return core.Command{
		Name:        "provider",
		Description: "Zeigt Provider an oder wechselt den aktiven Provider",
		Run:         m.runProviderCommand,
	}
}

func (m *ModelExtension) modelCommand() core.Command {
	return core.Command{
		Name:        "model",
		Description: "Zeigt Modelle an oder wechselt das aktive Modell",
		Run:         m.runModelCommand,
	}
}

// FormatModelWithReasoning hängt die konfigurierte Reasoning-/Effort-Stufe
// mit Bindestrich an den Modellnamen an, sofern sie gesetzt und nicht "default" ist.
func FormatModelWithReasoning(model, reasoning string) string {
	m := strings.TrimSpace(model)
	r := strings.TrimSpace(reasoning)
	if m == "" || r == "" || strings.EqualFold(r, "default") {
		return m
	}
	return m + "-" + r
}

// ModelReasoningLevel liest die konfigurierte Reasoning-/Effort-Stufe für
// provName/modelID aus cfg und gibt "" zurück, wenn nichts oder "default" gesetzt ist.
func ModelReasoningLevel(cfg *core.Config, provName, modelID string) string {
	if cfg == nil || strings.TrimSpace(provName) == "" || strings.TrimSpace(modelID) == "" {
		return ""
	}
	var prov llm.Provider
	if loaded, ok := llm.ProviderFromConfig(cfg, provName); ok {
		prov = loaded
	} else {
		prov = llm.Provider{Name: provName}
		prov.Normalize()
	}
	fieldPath, err := reasoningFieldPath(prov)
	if err != nil {
		fieldPath = []string{DefaultReasoningField}
	}
	lvl := currentReasoningLevel(cfg, provName, modelID, fieldPath)
	if strings.EqualFold(lvl, "default") {
		return ""
	}
	return lvl
}

func (m *ModelExtension) onStatuslineItems(call *core.Call) error {
	provName, modelID := m.ActiveSelection()
	short := shortProgressModel(modelID)
	text := ""
	if short != "" {
		effort := ModelReasoningLevel(m.config(), provName, modelID)
		text = "✻ " + FormatModelWithReasoning(short, effort)
	}
	appendStatuslineItem(call, Item{
		Title: "model",
		Text:  text,
	})
	return nil
}

// RegisterHooks registriert den llm.current-Hook sowie das Statusline-Item "model".
func (m *ModelExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("llm.current", -10, m.onLLMCurrent)
	hooks.After("statusline.items", -4, m.onStatuslineItems)
}

// RegisterCommands registriert /provider und /model in cmds.
func (m *ModelExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(m.providerCommand())
	cmds.Register(m.modelCommand())
}

// Register registriert Hooks und Commands von ModelExtension.
func (m *ModelExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	m.RegisterHooks(hooks)
	m.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte model-Plugin für die PluginRegistry.
func (m *ModelExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "model",
		Meta: core.PluginMeta{
			Description: "Provider- und Modellauswahl (/provider, /model) inklusive Auswahl-Hooks",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("llm.current", -10, m.onLLMCurrent)
			reg.After("statusline.items", -4, m.onStatuslineItems)
			reg.RegisterCommand(m.providerCommand())
			reg.RegisterCommand(m.modelCommand())
		},
	}
}
