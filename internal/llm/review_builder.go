package llm

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const defaultReviewReasoningField = "reasoning_effort"

var knownReasoningFieldPaths = [][]string{
	{"reasoning_effort"},
	{"reasoning", "effort"},
	{"output_config", "effort"},
	{"generationConfig", "thinkingConfig", "thinkingLevel"},
}

// ReviewRequestBuilder konstruiert deterministische, isolierte LLM-Requests für
// Reviewer-Aufrufe in einer festen 5-stufigen Merge-Pipeline ohne Mutation der Eingaben.
type ReviewRequestBuilder struct {
	Provider    Provider
	Model       string
	Messages    []Message
	TriggerBody map[string]any
	Reasoning   string
	Headers     map[string]string
	MaxRetries  int
	OnText      func(string)
	OnThink     func(string)
	OnCall      func(ToolCall)
	Extras      map[string]any
}

// NewReviewRequestBuilder erzeugt einen ReviewRequestBuilder für Provider und Modell.
func NewReviewRequestBuilder(provider Provider, model string) *ReviewRequestBuilder {
	return &ReviewRequestBuilder{
		Provider: provider.Clone(),
		Model:    strings.TrimSpace(model),
	}
}

// WithMessages setzt die Nachrichtenliste für den Review-Request.
func (b *ReviewRequestBuilder) WithMessages(messages []Message) *ReviewRequestBuilder {
	b.Messages = CloneMessages(messages)
	return b
}

// WithTriggerBody setzt den Trigger-Body (Stufe 3 der Merge-Pipeline).
func (b *ReviewRequestBuilder) WithTriggerBody(body map[string]any) *ReviewRequestBuilder {
	if body != nil {
		b.TriggerBody = cloneAnyValue(body).(map[string]any)
	} else {
		b.TriggerBody = nil
	}
	return b
}

// WithReasoning setzt die gewünschte Reasoning-Stufe (Stufe 4 der Merge-Pipeline).
func (b *ReviewRequestBuilder) WithReasoning(reasoning string) *ReviewRequestBuilder {
	b.Reasoning = reasoning
	return b
}

// WithHeaders setzt zusätzliche Request-Header.
func (b *ReviewRequestBuilder) WithHeaders(headers map[string]string) *ReviewRequestBuilder {
	if headers != nil {
		b.Headers = maps.Clone(headers)
	} else {
		b.Headers = nil
	}
	return b
}

// WithMaxRetries setzt die maximale Retry-Anzahl pro Kandidat.
func (b *ReviewRequestBuilder) WithMaxRetries(maxRetries int) *ReviewRequestBuilder {
	b.MaxRetries = maxRetries
	return b
}

// Build erzeugt das isolierte llm.Request in fester 5-stufiger Reihenfolge:
// (1) Provider.Body, (2) Provider.Models[model].Body, (3) TriggerBody,
// (4) Reasoning-Mapping inklusive Konfliktprüfung im TriggerBody,
// (5) Isolations-Sperren (Entfernung von Session-/Tool-Feldern und bedingtes store: false).
func (b *ReviewRequestBuilder) Build() (Request, error) {
	if b == nil {
		return Request{}, errors.New("ReviewRequestBuilder darf nicht nil sein")
	}
	prov := b.Provider.Clone()
	if strings.TrimSpace(prov.Name) == "" {
		return Request{}, errors.New("ReviewRequestBuilder: Provider.Name darf nicht leer sein")
	}
	model := strings.TrimSpace(b.Model)
	if model == "" {
		return Request{}, errors.New("ReviewRequestBuilder: Model darf nicht leer sein")
	}
	prov.Normalize()

	// Stufe 1: Provider.Body
	body := make(map[string]any)
	if len(prov.Body) > 0 {
		body = deepMergeBody(body, prov.Body)
	}

	// Stufe 2: Provider.Models[model].Body
	if modelBody := modelBodyForProvider(prov, model); len(modelBody) > 0 {
		body = deepMergeBody(body, modelBody)
	}

	// Stufe 3: triggerBody
	if len(b.TriggerBody) > 0 {
		body = deepMergeBody(body, b.TriggerBody)
	}
	body = cleanBodyMap(body)

	// Stufe 4: Reasoning-Mapping via Provider.Reasoning.Field (Fallback reasoning_effort)
	reasoning := strings.ToLower(strings.TrimSpace(b.Reasoning))
	if reasoning != "" {
		fieldPath, err := parseReasoningFieldPath(prov.Reasoning.Field)
		if err != nil {
			return Request{}, fmt.Errorf("Konfigurationsfehler: %w", err)
		}
		if err := validateTriggerReasoningConflict(b.TriggerBody, fieldPath, reasoning); err != nil {
			return Request{}, err
		}
		clearConflictingReasoningFields(body, fieldPath)
		if reasoning != "default" {
			setNestedBodyValue(body, fieldPath, reasoning)
		}
		body = cleanBodyMap(body)
	}

	// Stufe 5: Isolations-Sperren
	_, hadPrevResponseID := body["previous_response_id"]
	_, hasStore := body["store"]
	supportsStore := hasStore || supportsResponsesStore(prov, body, hadPrevResponseID)

	delete(body, "previous_response_id")
	delete(body, "conversation_id")
	delete(body, "session_id")
	delete(body, "tools")

	if supportsStore {
		body["store"] = false
	}

	var headers map[string]string
	if len(b.Headers) > 0 {
		headers = maps.Clone(b.Headers)
	}
	var extras map[string]any
	if len(b.Extras) > 0 {
		extras = cloneAnyValue(b.Extras).(map[string]any)
	}

	return Request{
		Provider:   prov,
		Model:      model,
		Messages:   CloneMessages(b.Messages),
		Tools:      nil,
		Body:       body,
		Headers:    headers,
		OnText:     b.OnText,
		OnThink:    b.OnThink,
		OnCall:     b.OnCall,
		Extras:     extras,
		Isolated:   true,
		MaxRetries: b.MaxRetries,
	}, nil
}

func modelBodyForProvider(prov Provider, model string) map[string]any {
	if len(prov.Models) == 0 || model == "" {
		return nil
	}
	rawEntry, ok := prov.Models[model]
	if !ok || rawEntry == nil {
		return nil
	}
	entryMap, ok := rawEntry.(map[string]any)
	if !ok || entryMap == nil {
		return nil
	}
	body, ok := entryMap["body"].(map[string]any)
	if !ok || len(body) == 0 {
		return nil
	}
	return body
}

func deepMergeBody(dst, src map[string]any) map[string]any {
	if dst == nil {
		dst = make(map[string]any)
	}
	for k, v := range src {
		if srcMap, ok := v.(map[string]any); ok {
			if dstMap, exists := dst[k].(map[string]any); exists {
				dst[k] = deepMergeBody(dstMap, srcMap)
				continue
			}
			dst[k] = deepMergeBody(nil, srcMap)
			continue
		}
		dst[k] = cloneAnyValue(v)
	}
	return dst
}

func cleanBodyMap(m map[string]any) map[string]any {
	cleaned := cleanBodyMapRec(m)
	if cleaned == nil {
		return make(map[string]any)
	}
	return cleaned
}

func cleanBodyMapRec(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if v == nil {
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			cleaned := cleanBodyMapRec(sub)
			if len(cleaned) == 0 {
				continue
			}
			out[k] = cleaned
			continue
		}
		out[k] = cloneAnyValue(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseReasoningFieldPath(field string) ([]string, error) {
	f := strings.TrimSpace(field)
	if f == "" {
		f = defaultReviewReasoningField
	}
	trimmed := strings.Trim(f, "/")
	if trimmed == "" {
		return nil, fmt.Errorf("Reasoning-Feldpfad %q darf nicht leer sein", field)
	}
	raw := strings.Split(trimmed, "/")
	parts := make([]string, 0, len(raw))
	for _, seg := range raw {
		s := strings.TrimSpace(seg)
		if s == "" {
			return nil, fmt.Errorf("ungültiger Reasoning-Feldpfad %q", field)
		}
		parts = append(parts, s)
	}
	return parts, nil
}

func lookupNestedBodyValue(m map[string]any, path []string) (val any, exists bool, blocked bool) {
	if len(m) == 0 || len(path) == 0 {
		return nil, false, false
	}
	curMap := m
	for i, seg := range path {
		val, ok := curMap[seg]
		if !ok {
			return nil, false, false
		}
		if i == len(path)-1 {
			return val, true, false
		}
		sub, isMap := val.(map[string]any)
		if !isMap || sub == nil {
			return val, true, true
		}
		curMap = sub
	}
	return nil, false, false
}

func validateTriggerReasoningConflict(triggerBody map[string]any, fieldPath []string, reasoning string) error {
	if len(triggerBody) == 0 {
		return nil
	}

	val, exists, blocked := lookupNestedBodyValue(triggerBody, fieldPath)
	if blocked {
		return fmt.Errorf("Konfigurationsfehler: triggerBody blockiert Reasoning-Pfad %q", strings.Join(fieldPath, "/"))
	}
	if exists {
		if reasoning == "default" {
			if val != nil {
				return fmt.Errorf("Konfigurationsfehler: triggerBody setzt %s=%v im Widerspruch zu reasoning=%q", strings.Join(fieldPath, "/"), val, reasoning)
			}
		} else {
			s, ok := val.(string)
			if !ok || !strings.EqualFold(strings.TrimSpace(s), reasoning) {
				return fmt.Errorf("Konfigurationsfehler: triggerBody setzt %s=%v im Widerspruch zu reasoning=%q", strings.Join(fieldPath, "/"), val, reasoning)
			}
		}
	}

	for _, otherPath := range knownReasoningFieldPaths {
		if slices.Equal(otherPath, fieldPath) {
			continue
		}
		otherVal, otherExists, otherBlocked := lookupNestedBodyValue(triggerBody, otherPath)
		if (otherExists || otherBlocked) && otherVal != nil {
			return fmt.Errorf("Konfigurationsfehler: triggerBody enthält widersprechendes Reasoning-Feld %q (%v) für reasoning=%q", strings.Join(otherPath, "/"), otherVal, reasoning)
		}
	}

	if !slices.Equal(fieldPath, []string{"reasoning"}) {
		if rawReasoning, ok := triggerBody["reasoning"]; ok && rawReasoning != nil {
			if _, isMap := rawReasoning.(map[string]any); !isMap {
				return fmt.Errorf("Konfigurationsfehler: triggerBody enthält widersprechendes Reasoning-Feld %q (%v) für reasoning=%q", "reasoning", rawReasoning, reasoning)
			}
		}
	}

	return nil
}

func clearConflictingReasoningFields(body map[string]any, fieldPath []string) {
	if len(body) == 0 {
		return
	}
	for _, otherPath := range knownReasoningFieldPaths {
		if slices.Equal(otherPath, fieldPath) {
			continue
		}
		deleteNestedBodyValue(body, otherPath)
	}
	if !slices.Equal(fieldPath, []string{"reasoning"}) {
		if rawReasoning, ok := body["reasoning"]; ok {
			if _, isMap := rawReasoning.(map[string]any); !isMap {
				delete(body, "reasoning")
			}
		}
	}
	deleteNestedBodyValue(body, fieldPath)
}

func setNestedBodyValue(m map[string]any, path []string, val any) {
	if len(path) == 0 || m == nil {
		return
	}
	cur := m
	for i := 0; i < len(path)-1; i++ {
		seg := path[i]
		next, ok := cur[seg].(map[string]any)
		if !ok || next == nil {
			next = make(map[string]any)
			cur[seg] = next
		}
		cur = next
	}
	cur[path[len(path)-1]] = val
}

func deleteNestedBodyValue(m map[string]any, path []string) {
	if len(path) == 0 || m == nil {
		return
	}
	if len(path) == 1 {
		delete(m, path[0])
		return
	}
	sub, ok := m[path[0]].(map[string]any)
	if !ok || sub == nil {
		return
	}
	deleteNestedBodyValue(sub, path[1:])
	if len(sub) == 0 {
		delete(m, path[0])
	}
}

func supportsResponsesStore(prov Provider, body map[string]any, hadPrevResponseID bool) bool {
	api := strings.ToLower(strings.TrimSpace(prov.EffectiveAPI()))
	if api == "anthropic" || api == "gemini" {
		return false
	}
	if api == "codex" || api == "responses" || api == "openai-responses" {
		return true
	}
	if hadPrevResponseID {
		return true
	}
	if strings.Contains(strings.ToLower(strings.TrimSpace(prov.URL)), "/responses") {
		return true
	}
	for _, key := range []string{"input", "instructions", "max_output_tokens"} {
		if _, ok := body[key]; ok {
			return true
		}
	}
	return false
}
