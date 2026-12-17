package review

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// DefaultTaskID ist der Fallback-Schlüssel, falls keine Session- oder Task-ID gebunden ist.
const DefaultTaskID = "default"

type taskIDContextKey struct{}

// WithTaskID bindet eine Session-/Task-ID an ctx für das Writer-Tracking.
func WithTaskID(ctx context.Context, taskID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(taskID)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, taskIDContextKey{}, trimmed)
}

// TaskIDFromContext liest eine per WithTaskID gebundene Session-/Task-ID aus ctx.
func TaskIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(taskIDContextKey{}).(string)
	return strings.TrimSpace(v)
}

// WriterCall protokolliert ein einzelnes (provider, model, vendor)-Tupel eines Writer-Calls.
type WriterCall struct {
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
	Vendor   string    `json:"vendor"`
	Failed   bool      `json:"failed,omitempty"`
	At       time.Time `json:"at,omitempty"`
}

// WriterSnapshot bündelt alle für eine Session-/Task-ID erfassten Writer-Aufrufe,
// eindeutigen Vendoren und eindeutigen Modell-IDs.
type WriterSnapshot struct {
	TaskID        string       `json:"task_id"`
	Calls         []WriterCall `json:"calls,omitempty"`
	WriterVendors []string     `json:"writer_vendors"`
	WriterModels  []string     `json:"writer_models"`
}

// IndependenceResult beschreibt das Ergebnis der Anbieterunabhängigkeitsprüfung.
// Bei leerem oder unbekanntem writerVendors bleibt Open=true (fail-loud offen).
type IndependenceResult struct {
	Independent bool   `json:"independent"`
	Open        bool   `json:"open"`
	Reason      string `json:"reason,omitempty"`
}

type taskRecord struct {
	calls   []WriterCall
	vendors []string
	models  []string
}

// WriterTracker erfasst über After("llm.complete", ...) alle nicht-isolierten
// Writer-LLM-Aufrufe je aktiver Session-/Task-ID (inkl. fehlgeschlagener Calls).
type WriterTracker struct {
	Config       *core.Config
	ReviewConfig *Config
	Store        *chat.Store
	Now          func() time.Time
	TaskIDFunc   func(context.Context, *core.Call) string

	mu           sync.RWMutex
	activeTaskID string
	tasks        map[string]*taskRecord
}

// NewWriterTracker erzeugt einen neuen WriterTracker für das Review-Plugin.
func NewWriterTracker(cfg *core.Config, store *chat.Store) *WriterTracker {
	return &WriterTracker{
		Config: cfg,
		Store:  store,
		tasks:  make(map[string]*taskRecord),
	}
}

func (t *WriterTracker) now() time.Time {
	if t != nil && t.Now != nil {
		return t.Now()
	}
	return time.Now().UTC()
}

func (t *WriterTracker) effectiveReviewConfig() Config {
	if t != nil && t.ReviewConfig != nil {
		return *t.ReviewConfig
	}
	if t != nil && t.Config != nil {
		if rc, err := LoadConfig(t.Config); err == nil {
			return rc
		}
	}
	return DefaultConfig()
}

// SetActiveTaskID setzt die aktive Fallback-Session-/Task-ID für Aufrufe ohne Kontext-ID.
func (t *WriterTracker) SetActiveTaskID(taskID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.activeTaskID = strings.TrimSpace(taskID)
	t.mu.Unlock()
}

// ActiveTaskID liefert die explizit gesetzte aktive Task-ID oder die Store-ID bzw. DefaultTaskID.
func (t *WriterTracker) ActiveTaskID() string {
	if t == nil {
		return DefaultTaskID
	}
	t.mu.RLock()
	active := t.activeTaskID
	t.mu.RUnlock()
	if active != "" {
		return active
	}
	if t.Store != nil {
		if id := strings.TrimSpace(t.Store.ID()); id != "" {
			return id
		}
	}
	return DefaultTaskID
}

// RegisterHooks registriert den After-Hook auf "llm.complete" in hooks.
func (t *WriterTracker) RegisterHooks(hooks *core.HookRegistry) {
	if t == nil || hooks == nil {
		return
	}
	hooks.After("llm.complete", 0, t.onLLMComplete)
}

// RegisterOnRegistrar registriert den After-Hook auf "llm.complete" über einen PluginRegistrar.
func (t *WriterTracker) RegisterOnRegistrar(reg *core.PluginRegistrar) {
	if t == nil || reg == nil {
		return
	}
	reg.After("llm.complete", 0, t.onLLMComplete)
}

func (t *WriterTracker) onLLMComplete(call *core.Call) error {
	if t == nil || call == nil {
		return nil
	}
	if llm.IsIsolatedContext(call.Context) {
		return nil
	}

	req, hasReq := extractRequestFromCall(call)
	if hasReq && req.Isolated {
		return nil
	}
	resp, _ := extractResponseFromCall(call)

	provider := strings.TrimSpace(req.Provider.Name)
	if provider == "" {
		provider = strings.TrimSpace(resp.Provider)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(resp.Model)
	}

	taskID := t.resolveTaskID(call)
	failed := call.Err != nil
	t.recordCall(taskID, provider, model, failed)
	return nil
}

func (t *WriterTracker) resolveTaskID(call *core.Call) string {
	if call != nil {
		if id := TaskIDFromContext(call.Context); id != "" {
			return id
		}
		if call.Extras != nil {
			for _, key := range []string{"task_id", "session_id"} {
				if raw, ok := call.Extras[key].(string); ok && strings.TrimSpace(raw) != "" {
					return strings.TrimSpace(raw)
				}
			}
		}
		if st := storeFromCall(call); st != nil {
			if id := strings.TrimSpace(st.ID()); id != "" {
				return id
			}
		}
		if t.TaskIDFunc != nil {
			if id := strings.TrimSpace(t.TaskIDFunc(call.Context, call)); id != "" {
				return id
			}
		}
	}
	return t.ActiveTaskID()
}

func (t *WriterTracker) recordCall(taskID, provider, model string, failed bool) {
	cleanTask := strings.TrimSpace(taskID)
	if cleanTask == "" {
		cleanTask = DefaultTaskID
	}

	rc := t.effectiveReviewConfig()
	resolution := ResolveVendor(rc, provider, model)
	vendor := resolution.Vendor
	if vendor == "" {
		vendor = VendorUnknown
	}

	entry := WriterCall{
		Provider: NormalizeProviderName(provider),
		Model:    strings.TrimSpace(model),
		Vendor:   vendor,
		Failed:   failed,
		At:       t.now(),
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tasks == nil {
		t.tasks = make(map[string]*taskRecord)
	}
	rec, exists := t.tasks[cleanTask]
	if !exists {
		rec = &taskRecord{}
		t.tasks[cleanTask] = rec
	}
	rec.calls = append(rec.calls, entry)
	if !slices.Contains(rec.vendors, vendor) {
		rec.vendors = append(rec.vendors, vendor)
	}
	if entry.Model != "" && !slices.Contains(rec.models, entry.Model) {
		rec.models = append(rec.models, entry.Model)
	}
}

// Calls liefert eine Kopie der aufgezeichneten Writer-Calls für taskID.
func (t *WriterTracker) Calls(taskID string) []WriterCall {
	if t == nil {
		return nil
	}
	cleanTask := t.normalizeLookupTaskID(taskID)

	t.mu.RLock()
	defer t.mu.RUnlock()
	rec, ok := t.tasks[cleanTask]
	if !ok || len(rec.calls) == 0 {
		return nil
	}
	return slices.Clone(rec.calls)
}

// Snapshot liefert einen konsistenten Snapshot (Calls, writerVendors, writerModels) für taskID.
func (t *WriterTracker) Snapshot(taskID string) WriterSnapshot {
	cleanTask := t.normalizeLookupTaskID(taskID)
	snap := WriterSnapshot{
		TaskID: cleanTask,
	}
	if t == nil {
		return snap
	}

	t.mu.RLock()
	defer t.mu.RUnlock()
	rec, ok := t.tasks[cleanTask]
	if !ok {
		return snap
	}
	snap.Calls = slices.Clone(rec.calls)
	snap.WriterVendors = slices.Clone(rec.vendors)
	snap.WriterModels = slices.Clone(rec.models)
	return snap
}

// Reset löscht die protokollierten Writer-Calls für taskID.
func (t *WriterTracker) Reset(taskID string) {
	if t == nil {
		return
	}
	cleanTask := t.normalizeLookupTaskID(taskID)
	t.mu.Lock()
	delete(t.tasks, cleanTask)
	t.mu.Unlock()
}

func (t *WriterTracker) normalizeLookupTaskID(taskID string) string {
	clean := strings.TrimSpace(taskID)
	if clean != "" {
		return clean
	}
	return t.ActiveTaskID()
}

// CheckIndependence prüft fail-loud, ob reviewerVendor gegenüber den im Snapshot
// erfassten writerVendors unabhängig ist. Bei leerem oder unbekanntem writerVendors
// sowie unbekanntem reviewerVendor bleibt die Unabhängigkeit offen (Open=true, Independent=false).
func (s WriterSnapshot) CheckIndependence(reviewerVendor string) IndependenceResult {
	return CheckVendorIndependence(s.WriterVendors, reviewerVendor)
}

// CheckVendorIndependence prüft fail-loud die Anbieterunabhängigkeit zwischen
// writerVendors und reviewerVendor.
func CheckVendorIndependence(writerVendors []string, reviewerVendor string) IndependenceResult {
	if len(writerVendors) == 0 {
		return IndependenceResult{
			Independent: false,
			Open:        true,
			Reason:      "writerVendors ist leer: Unabhängigkeit bleibt fail-loud offen",
		}
	}

	normReviewer := NormalizeVendor(reviewerVendor)
	if normReviewer == "" || normReviewer == VendorUnknown {
		return IndependenceResult{
			Independent: false,
			Open:        true,
			Reason:      "Reviewer-Vendor ist unbekannt (unknown): Unabhängigkeit bleibt fail-loud offen",
		}
	}

	for _, wv := range writerVendors {
		normWriter := NormalizeVendor(wv)
		if normWriter == "" || normWriter == VendorUnknown {
			return IndependenceResult{
				Independent: false,
				Open:        true,
				Reason:      "writerVendors enthält unbekannten Vendor (unknown): Unabhängigkeit bleibt fail-loud offen",
			}
		}
	}

	for _, wv := range writerVendors {
		if NormalizeVendor(wv) == normReviewer {
			return IndependenceResult{
				Independent: false,
				Open:        false,
				Reason:      "Reviewer-Vendor stimmt mit Writer-Vendor überein",
			}
		}
	}

	return IndependenceResult{
		Independent: true,
		Open:        false,
	}
}

func extractRequestFromCall(call *core.Call) (llm.Request, bool) {
	if call == nil {
		return llm.Request{}, false
	}
	for _, arg := range call.Args {
		switch v := arg.(type) {
		case llm.Request:
			return v, true
		case *llm.Request:
			if v != nil {
				return *v, true
			}
		}
	}
	return llm.Request{}, false
}

func extractResponseFromCall(call *core.Call) (llm.Response, bool) {
	if call == nil {
		return llm.Response{}, false
	}
	switch r := call.Result.(type) {
	case llm.Response:
		return r, true
	case *llm.Response:
		if r != nil {
			return *r, true
		}
	}
	for _, arg := range call.Args {
		switch a := arg.(type) {
		case llm.Response:
			return a, true
		case *llm.Response:
			if a != nil {
				return *a, true
			}
		}
	}
	return llm.Response{}, false
}

func storeFromCall(call *core.Call) *chat.Store {
	if call == nil {
		return nil
	}
	for _, arg := range call.Args {
		if st, ok := arg.(*chat.Store); ok && st != nil {
			return st
		}
	}
	return nil
}
