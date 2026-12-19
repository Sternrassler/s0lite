package chat

import (
	"encoding/json"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/redact"
)

func redactAnyValue(v any) any {
	switch x := v.(type) {
	case string:
		return redact.Text(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isSecretMetaKey(k) && val != nil {
				if s, ok := val.(string); !ok || s != "" {
					out[k] = redact.Placeholder
					continue
				}
			}
			out[k] = redactAnyValue(val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, val := range x {
			if isSecretMetaKey(k) && val != "" {
				out[k] = redact.Placeholder
				continue
			}
			out[k] = redact.Text(val)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, val := range x {
			out[i] = redact.Text(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = redactAnyValue(val)
		}
		return out
	default:
		return v
	}
}

func redactMeta(meta map[string]any) map[string]any {
	if meta == nil {
		return nil
	}
	if out, ok := redactAnyValue(cloneAny(meta)).(map[string]any); ok {
		return out
	}
	return nil
}

func redactMessages(msgs []llm.Message) []llm.Message {
	cloned := llm.CloneMessages(msgs)
	for i := range cloned {
		switch content := cloned[i].Content.(type) {
		case string:
			cloned[i].Content = redact.Text(content)
		case []llm.ContentPart:
			for j := range content {
				if content[j].Text != "" {
					content[j].Text = redact.Text(content[j].Text)
				}
				if content[j].ImageURL != nil && content[j].ImageURL.URL != "" && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(content[j].ImageURL.URL)), "data:image/") {
					content[j].ImageURL.URL = redact.Text(content[j].ImageURL.URL)
				}
			}
			cloned[i].Content = content
		}
		for j := range cloned[i].ToolCalls {
			if cloned[i].ToolCalls[j].Function.Arguments != "" {
				cloned[i].ToolCalls[j].Function.Arguments = redactJSONOrText(cloned[i].ToolCalls[j].Function.Arguments)
			}
		}
		if len(cloned[i].Extras) > 0 {
			if red, ok := redactAnyValue(cloned[i].Extras).(map[string]any); ok {
				cloned[i].Extras = red
			}
		}
	}
	return cloned
}

func redactScrollback(events []ScrollbackEvent) []ScrollbackEvent {
	out := make([]ScrollbackEvent, len(events))
	for i, ev := range events {
		ev.Text = redact.Text(ev.Text)
		out[i] = ev
	}
	return out
}

func redactInputs(inputs []string) []string {
	out := make([]string, len(inputs))
	for i, in := range inputs {
		out[i] = redact.Text(in)
	}
	return out
}

func isSecretMetaKey(key string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
	if norm == "" {
		return false
	}
	switch norm {
	case "key", "api_key", "access_key", "private_key", "signing_key", "encryption_key", "master_key", "secret_key", "client_key", "session_key", "auth_key":
		return true
	}
	for _, suffix := range []string{"_api_key", "_access_key", "_private_key", "_signing_key", "_encryption_key", "_master_key", "_secret_key", "_client_key", "_session_key", "_auth_key"} {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	for _, tok := range strings.Split(norm, "_") {
		switch tok {
		case "secret", "token", "password", "passwd", "pwd", "passphrase", "apikey", "accesskey", "auth", "credential", "credentials", "bearer":
			return true
		}
	}
	return false
}

func redactJSONOrText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var parsed any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&parsed); err == nil {
			if b, err := json.Marshal(redactAnyValue(parsed)); err == nil {
				return string(b)
			}
		}
	}
	return redact.Text(raw)
}
