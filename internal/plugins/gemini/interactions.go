package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	interactionsEndpoint       = "interactions:createPerUserQuota"
	interactionsStepsExtrasKey = "gemini.interactions_steps"
)

type interactionsContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Data     string `json:"data,omitempty"`
	URI      string `json:"uri,omitempty"`
}

type interactionsUserInputStep struct {
	Type    string                    `json:"type"`
	Content []interactionsContentPart `json:"content"`
}

type interactionsThoughtStep struct {
	Type      string                    `json:"type"`
	Signature string                    `json:"signature,omitempty"`
	Summary   []interactionsContentPart `json:"summary,omitempty"`
}

type interactionsModelOutputStep struct {
	Type      string                    `json:"type"`
	Signature string                    `json:"signature,omitempty"`
	Content   []interactionsContentPart `json:"content,omitempty"`
}

type interactionsFunctionCallStep struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
	Signature string `json:"signature,omitempty"`
}

type interactionsFunctionResultStep struct {
	Type   string                    `json:"type"`
	Name   string                    `json:"name,omitempty"`
	CallID string                    `json:"call_id,omitempty"`
	Result []interactionsContentPart `json:"result"`
}

type interactionsToolDef struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
}

func buildInteractionsPayload(req llm.Request) map[string]any {
	payload := make(map[string]any)
	for k, v := range req.Body {
		payload[k] = llm.CloneAnyValue(v)
	}
	// OpenAI Chat-Completions-Feld response_format wird von interactions:createPerUserQuota nicht unterstützt.
	delete(payload, "response_format")

	if modelID := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/"); modelID != "" {
		payload["model"] = modelID
	}
	payload["store"] = false
	payload["stream"] = true

	sysInstr, steps := buildInteractionsInputSteps(req.Messages)
	if sysInstr != "" {
		payload["system_instruction"] = sysInstr
	} else {
		delete(payload, "system_instruction")
	}
	payload["input"] = steps

	if len(req.Tools) > 0 {
		payload["tools"] = buildInteractionsToolDefs(req.Tools)
	} else {
		delete(payload, "tools")
	}

	normalizeInteractionsGenerationConfig(payload)
	return payload
}

func buildInteractionsInputSteps(messages []llm.Message) (string, []any) {
	var sysParts []string
	steps := make([]any, 0, len(messages))
	callNames := make(map[string]string)

	for _, msg := range messages {
		for _, tc := range msg.ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				callNames[tc.ID] = tc.Function.Name
			}
		}

		switch msg.Role {
		case llm.RoleSystem, llm.RoleDeveloper:
			if txt := msg.Text(); strings.TrimSpace(txt) != "" {
				sysParts = append(sysParts, txt)
			}
		case llm.RoleUser:
			if parts := buildInteractionsContentParts(msg.Parts()); len(parts) > 0 {
				steps = append(steps, interactionsUserInputStep{
					Type:    "user_input",
					Content: parts,
				})
			}
		case llm.RoleAssistant:
			steps = appendInteractionsAssistantSteps(steps, msg)
		case llm.RoleTool:
			fnName := strings.TrimSpace(msg.Name)
			if fnName == "" && msg.ToolCallID != "" {
				fnName = callNames[msg.ToolCallID]
			}
			resParts := buildInteractionsContentParts(msg.Parts())
			if len(resParts) == 0 {
				resParts = []interactionsContentPart{{Type: "text", Text: msg.Text()}}
			}
			steps = append(steps, interactionsFunctionResultStep{
				Type:   "function_result",
				Name:   fnName,
				CallID: strings.TrimSpace(msg.ToolCallID),
				Result: resParts,
			})
		}
	}

	return strings.Join(sysParts, "\n\n"), steps
}

func appendInteractionsAssistantSteps(steps []any, msg llm.Message) []any {
	if msg.Extras != nil {
		if saved := llm.ExtractSavedItems(msg.Extras[interactionsStepsExtrasKey]); len(saved) > 0 {
			return append(steps, saved...)
		}
	}
	if msg.Extras != nil {
		if reasoning, _ := msg.Extras["llm.reasoning"].(string); reasoning != "" {
			steps = append(steps, interactionsThoughtStep{
				Type:    "thought",
				Summary: []interactionsContentPart{{Type: "text", Text: reasoning}},
			})
		}
	}
	if txt := msg.Text(); txt != "" {
		steps = append(steps, interactionsModelOutputStep{
			Type:    "model_output",
			Content: []interactionsContentPart{{Type: "text", Text: txt}},
		})
	}
	for _, tc := range msg.ToolCalls {
		callID := strings.TrimSpace(tc.ID)
		if callID == "" {
			callID = llm.GenerateToolCallID()
		}
		steps = append(steps, interactionsFunctionCallStep{
			Type:      "function_call",
			ID:        callID,
			Name:      tc.Function.Name,
			Arguments: llm.ParseJSONObjectArgs(tc.Function.Arguments),
		})
	}
	return steps
}

func buildInteractionsContentParts(contentParts []llm.ContentPart) []interactionsContentPart {
	var parts []interactionsContentPart
	for _, p := range contentParts {
		if p.Type == llm.ContentTypeImageURL || p.ImageURL != nil {
			if p.ImageURL == nil {
				continue
			}
			imgURL := strings.TrimSpace(p.ImageURL.URL)
			if imgURL == "" {
				continue
			}
			if mime, data, ok := llm.ParseBase64DataURI(imgURL); ok {
				parts = append(parts, interactionsContentPart{
					Type:     "image",
					MimeType: mime,
					Data:     data,
				})
			} else {
				parts = append(parts, interactionsContentPart{
					Type: "image",
					URI:  imgURL,
				})
			}
			continue
		}
		if p.Text != "" {
			parts = append(parts, interactionsContentPart{
				Type: "text",
				Text: p.Text,
			})
		}
	}
	return parts
}

func buildInteractionsToolDefs(tools []llm.ToolDef) []interactionsToolDef {
	defs := make([]interactionsToolDef, 0, len(tools))
	for _, td := range tools {
		schema := emptyJSONObjectSchema()
		if td.Function.Parameters != nil {
			schema = llm.CloneAnyValue(td.Function.Parameters)
		}
		defs = append(defs, interactionsToolDef{
			Type:        "function",
			Name:        td.Function.Name,
			Description: td.Function.Description,
			Parameters:  schema,
		})
	}
	return defs
}

func normalizeInteractionsGenerationConfig(payload map[string]any) {
	var camelLevel string
	var includeThoughtsFalse bool

	genCamel, _ := payload["generationConfig"].(map[string]any)
	if tCfg, ok := genCamel["thinkingConfig"].(map[string]any); ok && tCfg != nil {
		camelLevel, _ = tCfg["thinkingLevel"].(string)
		if b, isBool := tCfg["includeThoughts"].(bool); isBool && !b {
			includeThoughtsFalse = true
		}
		delete(tCfg, "thinkingLevel")
		delete(tCfg, "includeThoughts")
		if len(tCfg) == 0 {
			delete(genCamel, "thinkingConfig")
		}
	}
	if genCamel != nil && len(genCamel) == 0 {
		delete(payload, "generationConfig")
	}

	genSnake, _ := payload["generation_config"].(map[string]any)
	snakeLevel, _ := genSnake["thinking_level"].(string)

	lvl := strings.ToLower(firstNonEmptyStr(snakeLevel, camelLevel))
	if lvl == "" || lvl == "default" {
		delete(genSnake, "thinking_level")
		if genSnake != nil && len(genSnake) == 0 {
			delete(payload, "generation_config")
		}
		return
	}

	if genSnake == nil {
		genSnake = make(map[string]any)
		payload["generation_config"] = genSnake
	}
	genSnake["thinking_level"] = lvl
	if _, exists := genSnake["thinking_summaries"]; !exists && lvl != "none" && lvl != "off" && !includeThoughtsFalse {
		genSnake["thinking_summaries"] = "auto"
	}
}

type interactionsSSEError struct {
	Code    any    `json:"code"`
	Status  string `json:"status"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (e *interactionsSSEError) hasContent() bool {
	if e == nil {
		return false
	}
	return e.Code != nil || strings.TrimSpace(e.Status) != "" || strings.TrimSpace(e.Type) != "" || strings.TrimSpace(e.Message) != ""
}

type interactionsSSEStep struct {
	Type             string                    `json:"type"`
	ID               string                    `json:"id"`
	Name             string                    `json:"name"`
	Signature        string                    `json:"signature"`
	ThoughtSignature string                    `json:"thought_signature"`
	Content          []interactionsContentPart `json:"content"`
	Summary          []interactionsContentPart `json:"summary"`
	Arguments        json.RawMessage           `json:"arguments"`
}

type interactionsSSEDelta struct {
	Type             string          `json:"type"`
	Text             string          `json:"text"`
	Content          json.RawMessage `json:"content"`
	Summary          json.RawMessage `json:"summary"`
	Signature        string          `json:"signature"`
	ThoughtSignature string          `json:"thought_signature"`
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	PartialArguments string          `json:"partial_arguments"`
	Arguments        json.RawMessage `json:"arguments"`
}

type interactionsSSEUsage struct {
	TotalInputTokens   int `json:"total_input_tokens"`
	TotalOutputTokens  int `json:"total_output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	TotalCachedTokens  int `json:"total_cached_tokens"`
	TotalThoughtTokens int `json:"total_thought_tokens"`
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	CachedTokens       int `json:"cached_tokens"`
	ThoughtTokens      int `json:"thought_tokens"`
	PromptTokens       int `json:"prompt_tokens"`
	CompletionTokens   int `json:"completion_tokens"`
}

type interactionsSSEInteraction struct {
	ID               string                `json:"id"`
	Model            string                `json:"model"`
	Status           string                `json:"status"`
	IncompleteReason string                `json:"incomplete_reason"`
	Usage            *interactionsSSEUsage `json:"usage"`
	Error            *interactionsSSEError `json:"error"`
}

type interactionsSSEEnvelope struct {
	EventType   string                      `json:"event_type"`
	Type        string                      `json:"type"`
	Index       int                         `json:"index"`
	Step        *interactionsSSEStep        `json:"step"`
	Delta       *interactionsSSEDelta       `json:"delta"`
	Interaction *interactionsSSEInteraction `json:"interaction"`
	Usage       *interactionsSSEUsage       `json:"usage"`
	Error       *interactionsSSEError       `json:"error"`
	Code        any                         `json:"code"`
	Status      string                      `json:"status"`
	Message     string                      `json:"message"`
}

type interactionsStepState struct {
	index      int
	stepType   string
	id         string
	name       string
	signature  string
	textBuf    strings.Builder
	thoughtBuf strings.Builder
	argsBuf    strings.Builder
	argsRaw    string
	closed     bool
}

type interactionsSSEState struct {
	ctx           context.Context
	client        *llm.Client
	req           llm.Request
	model         string
	stepsByIndex  map[int]*interactionsStepState
	stepOrder     []*interactionsStepState
	contentBuf    strings.Builder
	reasoningBuf  strings.Builder
	callSeq       int
	usage         llm.Usage
	receivedToken bool
	sawCompleted  bool
	blockedErr    error
	bufferBudget  llm.StreamBufferBudget
}

func newInteractionsSSEState(ctx context.Context, client *llm.Client, req llm.Request, modelID string) *interactionsSSEState {
	return &interactionsSSEState{
		ctx:          ctx,
		client:       client,
		req:          req,
		model:        modelID,
		stepsByIndex: make(map[int]*interactionsStepState),
	}
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNonEmptyText(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstPositiveInt(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func isGoogleErrorStatus(s string) bool {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "RESOURCE_EXHAUSTED", "UNAVAILABLE", "DEADLINE_EXCEEDED", "INTERNAL",
		"UNAUTHENTICATED", "PERMISSION_DENIED", "NOT_FOUND", "INVALID_ARGUMENT", "FAILED_PRECONDITION":
		return true
	default:
		return false
	}
}

func classifyInteractionsSSEError(errPayload *interactionsSSEError) *llm.HTTPError {
	if errPayload == nil {
		return llm.SSEErrorToHTTPError(&llm.SSEErrorPayload{Message: "Unbekannter Interactions-Stream-Fehler"})
	}
	var codeNum int
	var codeStr string
	switch v := errPayload.Code.(type) {
	case float64:
		codeNum = int(v)
	case int:
		codeNum = v
	case string:
		codeStr = strings.TrimSpace(v)
		if parsed, err := strconv.Atoi(codeStr); err == nil {
			codeNum = parsed
		}
	}
	if (codeNum >= 400 && codeNum <= 599) || isGoogleErrorStatus(errPayload.Status) || isGoogleErrorStatus(codeStr) {
		return classifyGeminiError(codeNum, firstNonEmptyStr(errPayload.Status, codeStr), errPayload.Message)
	}
	return llm.SSEErrorToHTTPError(&llm.SSEErrorPayload{
		Code:    errPayload.Code,
		Type:    firstNonEmptyStr(errPayload.Type, errPayload.Status),
		Message: errPayload.Message,
	})
}

func (s *interactionsSSEState) wrapError(errPayload *interactionsSSEError) error {
	httpErr := classifyInteractionsSSEError(errPayload)
	if s.receivedToken {
		return fmt.Errorf("%w: %w", llm.ErrStreamLost, httpErr)
	}
	return httpErr
}

func (s *interactionsSSEState) getOrStartStep(idx int, stepType string) *interactionsStepState {
	if st, ok := s.stepsByIndex[idx]; ok {
		if st.stepType == "" && stepType != "" {
			st.stepType = stepType
		}
		return st
	}
	st := &interactionsStepState{
		index:    idx,
		stepType: stepType,
	}
	s.stepsByIndex[idx] = st
	s.stepOrder = append(s.stepOrder, st)
	return st
}

func (s *interactionsSSEState) appendStreamText(stepBuf, totalBuf *strings.Builder, cb func(string), txt string) error {
	if txt == "" {
		return nil
	}
	if err := s.bufferBudget.Add(len(txt)); err != nil {
		return err
	}
	s.receivedToken = true
	stepBuf.WriteString(txt)
	totalBuf.WriteString(txt)
	if cb != nil {
		cb(txt)
	}
	return nil
}

func (s *interactionsSSEState) appendOutputText(step *interactionsStepState, txt string) error {
	return s.appendStreamText(&step.textBuf, &s.contentBuf, s.req.OnText, txt)
}

func (s *interactionsSSEState) appendThoughtText(step *interactionsStepState, txt string) error {
	return s.appendStreamText(&step.thoughtBuf, &s.reasoningBuf, s.req.OnThink, txt)
}

func (s *interactionsSSEState) appendSignature(step *interactionsStepState, sig string) error {
	if sig == "" {
		return nil
	}
	if err := s.bufferBudget.Add(len(sig)); err != nil {
		return err
	}
	step.signature += sig
	return nil
}

func extractTextFromContentParts(parts []interactionsContentPart) string {
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func extractTextFromRawContent(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if strings.HasPrefix(trimmed, "[") {
		var parts []interactionsContentPart
		if json.Unmarshal(raw, &parts) == nil {
			return extractTextFromContentParts(parts)
		}
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var part interactionsContentPart
		if json.Unmarshal(raw, &part) == nil {
			return part.Text
		}
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func (s *interactionsSSEState) applyRawArguments(step *interactionsStepState, raw json.RawMessage) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var strArg string
		if json.Unmarshal(raw, &strArg) == nil && strArg != "" {
			if err := s.bufferBudget.Add(len(strArg)); err != nil {
				return err
			}
			step.argsBuf.WriteString(strArg)
		}
		return nil
	}
	if err := s.bufferBudget.Add(len(trimmed)); err != nil {
		return err
	}
	step.argsRaw = trimmed
	return nil
}

func (s *interactionsSSEState) applyStepMetadata(step *interactionsStepState, meta *interactionsSSEStep) error {
	if meta == nil {
		return nil
	}
	if meta.ID != "" {
		step.id = meta.ID
	}
	if meta.Name != "" {
		step.name = meta.Name
	}
	if sig := firstNonEmptyStr(meta.Signature, meta.ThoughtSignature); sig != "" && step.signature == "" {
		if err := s.appendSignature(step, sig); err != nil {
			return err
		}
	}
	if step.stepType == "thought" && step.thoughtBuf.Len() == 0 {
		if txt := firstNonEmptyText(extractTextFromContentParts(meta.Summary), extractTextFromContentParts(meta.Content)); txt != "" {
			if err := s.appendThoughtText(step, txt); err != nil {
				return err
			}
		}
	}
	if step.stepType == "model_output" && step.textBuf.Len() == 0 {
		if txt := extractTextFromContentParts(meta.Content); txt != "" {
			if err := s.appendOutputText(step, txt); err != nil {
				return err
			}
		}
	}
	if step.stepType == "function_call" {
		if step.argsBuf.Len() == 0 && step.argsRaw == "" {
			if err := s.applyRawArguments(step, meta.Arguments); err != nil {
				return err
			}
		}
		s.receivedToken = true
		s.client.Calling(s.ctx, step.name)
	}
	return nil
}

func (s *interactionsSSEState) handleStepStart(idx int, meta *interactionsSSEStep) error {
	stepType := ""
	if meta != nil {
		stepType = strings.ToLower(strings.TrimSpace(meta.Type))
	}
	step := s.getOrStartStep(idx, stepType)
	return s.applyStepMetadata(step, meta)
}

func hasRawJSONContent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null" && trimmed != `""`
}

func inferInteractionsDeltaStepType(deltaType string, hasArgs bool) string {
	if hasArgs {
		return "function_call"
	}
	switch deltaType {
	case "thought_summary", "thought", "thought_signature", "signature":
		return "thought"
	case "arguments", "arguments_delta", "function_call":
		return "function_call"
	case "text":
		return "model_output"
	default:
		return ""
	}
}

func (s *interactionsSSEState) applyFunctionCallDelta(step *interactionsStepState, delta *interactionsSSEDelta) error {
	if delta.PartialArguments != "" {
		if err := s.bufferBudget.Add(len(delta.PartialArguments)); err != nil {
			return err
		}
		step.argsBuf.WriteString(delta.PartialArguments)
	} else if err := s.applyRawArguments(step, delta.Arguments); err != nil {
		return err
	}
	s.receivedToken = true
	s.client.Calling(s.ctx, step.name)
	return nil
}

func (s *interactionsSSEState) handleStepDelta(idx int, delta *interactionsSSEDelta) error {
	if delta == nil {
		return nil
	}
	deltaType := strings.ToLower(strings.TrimSpace(delta.Type))
	hasArgs := delta.PartialArguments != "" || hasRawJSONContent(delta.Arguments)

	step := s.getOrStartStep(idx, inferInteractionsDeltaStepType(deltaType, hasArgs))
	if delta.ID != "" {
		step.id = delta.ID
	}
	if delta.Name != "" {
		step.name = delta.Name
	}
	if sig := firstNonEmptyStr(delta.Signature, delta.ThoughtSignature); sig != "" {
		if err := s.appendSignature(step, sig); err != nil {
			return err
		}
	}
	if hasArgs {
		return s.applyFunctionCallDelta(step, delta)
	}

	switch deltaType {
	case "thought_summary", "thought":
		txt := firstNonEmptyText(delta.Text, extractTextFromRawContent(delta.Content), extractTextFromRawContent(delta.Summary))
		return s.appendThoughtText(step, txt)
	case "thought_signature", "signature":
		return nil
	case "arguments", "arguments_delta", "function_call":
		return s.applyFunctionCallDelta(step, delta)
	default:
		if step.stepType == "function_call" {
			return s.applyFunctionCallDelta(step, delta)
		}
		txt := firstNonEmptyText(delta.Text, extractTextFromRawContent(delta.Content))
		if step.stepType == "thought" {
			return s.appendThoughtText(step, txt)
		}
		return s.appendOutputText(step, txt)
	}
}

func (s *interactionsSSEState) handleStepStop(idx int, meta *interactionsSSEStep) error {
	stepType := ""
	if meta != nil {
		stepType = strings.ToLower(strings.TrimSpace(meta.Type))
	}
	step := s.getOrStartStep(idx, stepType)
	step.closed = true
	return s.applyStepMetadata(step, meta)
}

func (s *interactionsSSEState) applyUsage(u *interactionsSSEUsage) {
	if u == nil {
		return
	}
	in := firstPositiveInt(u.TotalInputTokens, u.InputTokens, u.PromptTokens)
	out := firstPositiveInt(u.TotalOutputTokens, u.OutputTokens, u.CompletionTokens)
	cached := firstPositiveInt(u.TotalCachedTokens, u.CachedTokens)
	thought := firstPositiveInt(u.TotalThoughtTokens, u.ThoughtTokens)

	s.usage.PromptTokens = in
	s.usage.CachedTokens = cached
	s.usage.TotalTokens = u.TotalTokens
	if u.TotalTokens >= in && u.TotalTokens > 0 {
		s.usage.CompletionTokens = u.TotalTokens - in
		return
	}
	s.usage.CompletionTokens = out + thought
	if s.usage.TotalTokens == 0 && (in > 0 || s.usage.CompletionTokens > 0) {
		s.usage.TotalTokens = in + s.usage.CompletionTokens
	}
}

func (s *interactionsSSEState) handleCompleted(env *interactionsSSEEnvelope) error {
	if env.Interaction != nil {
		if env.Interaction.Error != nil && env.Interaction.Error.hasContent() {
			return s.wrapError(env.Interaction.Error)
		}
		status := strings.ToLower(strings.TrimSpace(env.Interaction.Status))
		switch status {
		case "", "completed", "requires_action":
		case "incomplete":
			if isBlockedFinishReason(env.Interaction.IncompleteReason) {
				s.blockedErr = fmt.Errorf("Gemini-Antwort blockiert (%s)", env.Interaction.IncompleteReason)
				return llm.ErrStopSSE
			}
		case "failed":
			return s.wrapError(&interactionsSSEError{Status: "INTERNAL", Message: "Google-Interactions-Anfrage fehlgeschlagen"})
		default:
			return s.wrapError(&interactionsSSEError{Status: "INTERNAL", Message: fmt.Sprintf("Google-Interactions-Anfrage nicht erfolgreich abgeschlossen (%s)", status)})
		}
		if model := strings.TrimPrefix(strings.TrimSpace(env.Interaction.Model), "models/"); model != "" {
			s.model = model
		}
		if env.Interaction.Usage != nil {
			s.applyUsage(env.Interaction.Usage)
		}
	}
	if env.Usage != nil {
		s.applyUsage(env.Usage)
	}
	s.sawCompleted = true
	return nil
}

func (s *interactionsSSEState) processEvent(eventName, rawData string) error {
	trimmed := strings.TrimSpace(rawData)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	var env interactionsSSEEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return fmt.Errorf("ungültiges Interactions-SSE-Event: %w", err)
	}
	if env.Error != nil && env.Error.hasContent() {
		return s.wrapError(env.Error)
	}

	evType := firstNonEmptyStr(eventName, env.EventType, env.Type)
	switch evType {
	case "error":
		return s.wrapError(&interactionsSSEError{
			Code:    env.Code,
			Status:  env.Status,
			Type:    env.Type,
			Message: env.Message,
		})
	case "interaction.failed":
		errPayload := &interactionsSSEError{Status: "INTERNAL", Message: firstNonEmptyStr(env.Message, "Google-Interactions-Anfrage fehlgeschlagen")}
		if env.Interaction != nil && env.Interaction.Error != nil && env.Interaction.Error.hasContent() {
			errPayload = env.Interaction.Error
		}
		return s.wrapError(errPayload)
	case "step.start":
		return s.handleStepStart(env.Index, env.Step)
	case "step.delta":
		return s.handleStepDelta(env.Index, env.Delta)
	case "step.stop":
		return s.handleStepStop(env.Index, env.Step)
	case "interaction.completed", "interaction.complete":
		return s.handleCompleted(&env)
	default:
		return nil
	}
}

func marshalStepsToMaps(steps []any) []map[string]any {
	if len(steps) == 0 {
		return nil
	}
	raw, err := json.Marshal(steps)
	if err != nil {
		return nil
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}

func buildSavedTextStep(step *interactionsStepState) (any, bool) {
	txt := step.textBuf.String()
	if step.stepType == "thought" {
		txt = step.thoughtBuf.String()
	}
	if txt == "" && step.signature == "" {
		return nil, false
	}
	var parts []interactionsContentPart
	if txt != "" {
		parts = []interactionsContentPart{{Type: "text", Text: txt}}
	}
	if step.stepType == "thought" {
		return interactionsThoughtStep{
			Type:      "thought",
			Signature: step.signature,
			Summary:   parts,
		}, true
	}
	return interactionsModelOutputStep{
		Type:      "model_output",
		Signature: step.signature,
		Content:   parts,
	}, true
}

func (s *interactionsSSEState) buildResponse() (llm.Response, error) {
	if s.blockedErr != nil {
		return llm.Response{}, s.blockedErr
	}
	if !s.receivedToken && !s.sawCompleted {
		return llm.Response{}, fmt.Errorf("%w: leerer Interactions-SSE-Stream ohne Antwort", llm.ErrUnavailable)
	}
	if !s.sawCompleted {
		return llm.Response{}, fmt.Errorf("%w: Interactions-Stream vor interaction.completed unterbrochen", llm.ErrStreamLost)
	}

	var toolCalls []llm.ToolCall
	var savedSteps []any

	for _, step := range s.stepOrder {
		switch step.stepType {
		case "thought", "model_output":
			if saved, ok := buildSavedTextStep(step); ok {
				savedSteps = append(savedSteps, saved)
			}
		case "function_call":
			callID := strings.TrimSpace(step.id)
			if callID == "" {
				s.callSeq++
				callID = fmt.Sprintf("call_%d", s.callSeq)
			}
			argsStr := strings.TrimSpace(step.argsBuf.String())
			if argsStr == "" {
				argsStr = strings.TrimSpace(step.argsRaw)
			}
			if argsStr == "" {
				argsStr = "{}"
			}
			toolCalls = append(toolCalls, llm.ToolCall{
				ID:   callID,
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      step.name,
					Arguments: argsStr,
				},
			})
			savedSteps = append(savedSteps, interactionsFunctionCallStep{
				Type:      "function_call",
				ID:        callID,
				Name:      step.name,
				Arguments: llm.ParseJSONObjectArgs(argsStr),
				Signature: step.signature,
			})
		}
	}

	msg := llm.Message{
		Role:      llm.RoleAssistant,
		Content:   s.contentBuf.String(),
		ToolCalls: toolCalls,
	}
	if mapped := marshalStepsToMaps(savedSteps); len(mapped) > 0 {
		msg.Extras = map[string]any{
			interactionsStepsExtrasKey: mapped,
		}
	}
	if s.reasoningBuf.Len() > 0 {
		if msg.Extras == nil {
			msg.Extras = map[string]any{}
		}
		msg.Extras["llm.reasoning"] = s.reasoningBuf.String()
	}

	if s.req.OnCall != nil {
		for _, tc := range toolCalls {
			s.req.OnCall(tc)
		}
	}

	return llm.Response{
		Message:  msg,
		Usage:    s.usage,
		Model:    s.model,
		Provider: s.req.Provider.Name,
	}, nil
}

// CompleteInteractions führt eine Anfrage gegen die Google Interactions API
// (POST <baseUrl>/interactions:createPerUserQuota) per SSE-Streaming aus.
func (a *geminiAdapter) CompleteInteractions(ctx context.Context, client *llm.Client, req llm.Request) (llm.Response, error) {
	if client == nil {
		client = llm.DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}

	modelID := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
	if modelID == "" {
		return llm.Response{}, errors.New("Gemini-Modell darf nicht leer sein")
	}

	payload := buildInteractionsPayload(req)
	resp, err := client.Fetch(ctx, req.Provider, http.MethodPost, interactionsEndpoint, payload, req.Headers)
	if err != nil {
		return llm.Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return llm.Response{}, llm.ReadHTTPError(resp)
	}

	state := newInteractionsSSEState(ctx, client, req, modelID)
	if err := llm.RunSSEStream(ctx, client, resp.Body, &state.receivedToken, state.processEvent); err != nil {
		return llm.Response{}, err
	}
	return state.buildResponse()
}
