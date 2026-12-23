package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"tomato/internal/guard"
	"tomato/internal/store"
)

// messages returns the request's messages as maps.
func messages(req map[string]any) ([]map[string]any, error) {
	raw, ok := req["messages"].([]any)
	if !ok || len(raw) == 0 {
		return nil, errors.New("messages must be a non-empty array")
	}
	out := make([]map[string]any, len(raw))
	for i, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("messages[%d] must be an object", i)
		}
		if _, ok := m["role"].(string); !ok {
			return nil, fmt.Errorf("messages[%d].role is required", i)
		}
		out[i] = m
	}
	return out, nil
}

// textOf joins the text of a message, whether content is a string or parts.
func textOf(m map[string]any) string {
	switch c := m["content"].(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			if pm, ok := p.(map[string]any); ok {
				if t, ok := pm["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// redactRequest replaces PII everywhere text can travel: message content, text
// parts, names and the arguments of earlier tool calls.
func redactRequest(r *guard.Redactor, req map[string]any) {
	msgs, _ := req["messages"].([]any)
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		switch c := m["content"].(type) {
		case string:
			m["content"] = r.Redact(c)
		case []any:
			for _, p := range c {
				if pm, ok := p.(map[string]any); ok {
					if t, ok := pm["text"].(string); ok {
						pm["text"] = r.Redact(t)
					}
				}
			}
		}
		if n, ok := m["name"].(string); ok {
			m["name"] = r.Redact(n)
		}
		calls, _ := m["tool_calls"].([]any)
		for _, tc := range calls {
			t, _ := tc.(map[string]any)
			f, _ := t["function"].(map[string]any)
			if a, ok := f["arguments"].(string); ok {
				f["arguments"] = r.Redact(a)
			}
		}
	}
	if u, ok := req["user"].(string); ok {
		req["user"] = r.Redact(u)
	}
}

func hasImages(msgs []map[string]any) bool {
	for _, m := range msgs {
		if parts, ok := m["content"].([]any); ok {
			for _, p := range parts {
				if pm, ok := p.(map[string]any); ok && pm["type"] == "image_url" {
					return true
				}
			}
		}
	}
	return false
}

// estimateTokens is a rough count used only for budget reservations and when a
// provider reports no usage.
func estimateTokens(v any) int {
	b, _ := json.Marshal(v)
	return len(b)/4 + 1
}

func maxTokens(req map[string]any) int {
	for _, k := range []string{"max_completion_tokens", "max_tokens"} {
		if n, ok := req[k].(float64); ok && n > 0 {
			return int(n)
		}
	}
	return 512
}

// renderPrompt turns a registry reference into messages placed before the
// caller's own.
func renderPrompt(pv *store.PromptVersion, vars map[string]any) ([]any, error) {
	var missing []string
	out := []any{}
	for _, m := range pv.Messages {
		text := store.VarRe.ReplaceAllStringFunc(m.Content, func(s string) string {
			name := store.VarRe.FindStringSubmatch(s)[1]
			v, ok := vars[name]
			if !ok {
				missing = append(missing, name)
				return s
			}
			if str, ok := v.(string); ok {
				return str
			}
			b, _ := json.Marshal(v)
			return string(b)
		})
		out = append(out, map[string]any{"role": m.Role, "content": text})
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing prompt variables: %s", strings.Join(missing, ", "))
	}
	return out, nil
}
