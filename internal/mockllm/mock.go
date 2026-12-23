// Package mockllm is a fake OpenAI-compatible provider for tests, load tests
// and local development without keys. It is not used by the live deployment
// unless CATALOG points at the mock catalogue.
package mockllm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

type Server struct {
	// Delay is time to first byte; ChunkDelay separates stream chunks.
	Delay, ChunkDelay time.Duration
	// Fail, when non-zero, makes the named upstream ("alpha") return that status.
	Fail map[string]*atomic.Int64
	// Seen counts requests per upstream.
	Seen map[string]*atomic.Int64
	// Last holds the most recent request body, for tests.
	Last atomic.Value
}

func New() *Server {
	s := &Server{Fail: map[string]*atomic.Int64{}, Seen: map[string]*atomic.Int64{}}
	for _, n := range []string{"alpha", "beta"} {
		s.Fail[n], s.Seen[n] = &atomic.Int64{}, &atomic.Int64{}
	}
	return s
}

var orderRe = regexp.MustCompile(`TMT-\d{4}`)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if s.Seen[name] == nil {
		http.NotFound(w, r)
		return
	}
	s.Seen[name].Add(1)
	var req struct {
		Model    string           `json:"model"`
		Stream   bool             `json:"stream"`
		Messages []map[string]any `json:"messages"`
		Tools    []any            `json:"tools"`
		RF       map[string]any   `json:"response_format"`
	}
	var raw json.RawMessage
	if json.NewDecoder(r.Body).Decode(&raw) != nil || json.Unmarshal(raw, &req) != nil {
		http.Error(w, "bad json", 400)
		return
	}
	s.Last.Store(string(raw))
	if code := int(s.Fail[name].Load()); code != 0 {
		http.Error(w, `{"error":{"message":"mock failure"}}`, code)
		return
	}
	time.Sleep(s.Delay)

	var lastUser, allUser, toolResult, lastRole string
	for _, m := range req.Messages {
		c, _ := m["content"].(string)
		lastRole, _ = m["role"].(string)
		switch lastRole {
		case "user":
			lastUser = c
			allUser += " " + c
		case "tool":
			toolResult = c
		}
	}
	text := "Echo: " + lastUser
	switch {
	case strings.Contains(lastUser, "__json_bad") && len(req.Messages) < 2:
		text = "not json"
	case strings.Contains(allUser, "__json_bad") || req.RF != nil:
		text = `{"answer":"yes","confidence":1}`
	case strings.Contains(lastUser, "content policy") || strings.Contains(lastUser, "Is this text about"):
		text = "NO"
	case lastRole == "tool":
		text = "Here is what I found: " + toolResult
	}
	var calls []any
	if len(req.Tools) > 0 && lastRole == "user" {
		fn, args := "", map[string]any{}
		if id := orderRe.FindString(allUser); id != "" {
			fn, args = "get_order", map[string]any{"order_id": id}
		}
		if fn == "" {
			t, _ := req.Tools[0].(map[string]any)
			f, _ := t["function"].(map[string]any)
			fn, _ = f["name"].(string)
		}
		a, _ := json.Marshal(args)
		calls = []any{map[string]any{"id": fmt.Sprintf("call_%d", time.Now().UnixNano()), "type": "function",
			"function": map[string]any{"name": fn, "arguments": string(a)}}}
		text = ""
	}
	in := len(raw)/4 + 1
	out := len(text)/4 + 1
	usage := map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}
	finish := "stop"
	if calls != nil {
		finish = "tool_calls"
	}
	id := fmt.Sprintf("chatcmpl-mock-%d", time.Now().UnixNano())
	if !req.Stream {
		msg := map[string]any{"role": "assistant", "content": text}
		if calls != nil {
			msg["tool_calls"] = calls
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"id": id, "object": "chat.completion", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	send := func(delta map[string]any, fin any, u any) {
		ev := map[string]any{"id": id, "object": "chat.completion.chunk", "model": req.Model, "choices": []any{}}
		if u != nil {
			ev["usage"] = u
		} else {
			ev["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": fin}}
		}
		b, _ := json.Marshal(ev)
		fmt.Fprintf(w, "data: %s\n\n", b)
		rc.Flush()
	}
	send(map[string]any{"role": "assistant"}, nil, nil)
	for i, c := range calls {
		m := c.(map[string]any)
		m["index"] = i
		send(map[string]any{"tool_calls": []any{m}}, nil, nil)
	}
	for r := []rune(text); len(r) > 0; {
		n := min(6, len(r))
		time.Sleep(s.ChunkDelay)
		send(map[string]any{"content": string(r[:n])}, nil, nil)
		r = r[n:]
	}
	send(map[string]any{}, finish, nil)
	send(nil, nil, usage)
	fmt.Fprint(w, "data: [DONE]\n\n")
}
