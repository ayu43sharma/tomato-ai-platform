package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"tomato/internal/cache"
	"tomato/internal/core"
	"tomato/internal/embed"
	"tomato/internal/guard"
	"tomato/internal/store"
)

func usage(body map[string]any) (in, out int, ok bool) {
	u, ok := body["usage"].(map[string]any)
	if !ok {
		if x, _ := body["x_groq"].(map[string]any); x != nil {
			u, ok = x["usage"].(map[string]any)
		}
	}
	if !ok {
		return 0, 0, false
	}
	p, _ := u["prompt_tokens"].(float64)
	c, _ := u["completion_tokens"].(float64)
	// Some providers count hidden reasoning only in the total. It is billed as
	// output, so take whatever the total implies.
	if t, _ := u["total_tokens"].(float64); t-p > c {
		c = t - p
	}
	return int(p), int(c), true
}

func firstMessage(body map[string]any) map[string]any {
	ch, _ := body["choices"].([]any)
	if len(ch) == 0 {
		return nil
	}
	c, _ := ch[0].(map[string]any)
	m, _ := c["message"].(map[string]any)
	return m
}

func content(body map[string]any) string {
	s, _ := firstMessage(body)["content"].(string)
	return s
}

func (s *reqState) bill(m *core.Model, req map[string]any, body map[string]any, outText string) (in, out int) {
	in, out, ok := usage(body)
	if !ok {
		in, out = estimateTokens(req["messages"])+estimateTokens(req["tools"]), len(outText)/4+1
		s.tr.UsageEstimated = true
	}
	s.tr.PromptTokens, s.tr.OutputTokens = s.tr.PromptTokens+in, s.tr.OutputTokens+out
	s.tr.CostMicro += m.Cost(in, out)
	return
}

// respond handles a non-streaming answer, including schema validation and the
// single repair retry.
func (s *reqState) respond(ctx context.Context, u *upstream, c call, schema *guard.Schema, look *cache.Lookup) {
	body := u.body
	s.bill(u.model, c.req, body, content(body))
	msg := firstMessage(body)
	calls, _ := msg["tool_calls"].([]any)
	if schema != nil && len(calls) == 0 {
		text, verr := schema.Validate(content(body))
		s.tr.Detail.Schema = "valid"
		if verr != nil {
			repaired, m2, b2 := s.repair(ctx, c, content(body), verr.Error(), schema)
			if repaired == "" {
				s.tr.Detail.Schema = "failed"
				s.fail(422, "invalid_response_error", "schema_validation_failed", "the model did not return JSON matching your schema, even after one repair attempt: "+verr.Error())
				return
			}
			s.tr.Detail.Schema = "repaired"
			text, body, msg = repaired, b2, firstMessage(b2)
			s.headers(m2)
			u.model = m2
		}
		msg["content"] = text
	}
	s.w.Header().Set("X-Tomato-Schema", s.tr.Detail.Schema)

	// The repair body must report everything that was billed.
	body["usage"] = map[string]any{"prompt_tokens": s.tr.PromptTokens, "completion_tokens": s.tr.OutputTokens, "total_tokens": s.tr.PromptTokens + s.tr.OutputTokens}
	delete(body, "x_groq")

	out := content(body)
	s.tr.Detail.Output = core.Truncate(scrub(out), 500)
	for _, tc := range calls {
		t, _ := tc.(map[string]any)
		f, _ := t["function"].(map[string]any)
		n, _ := f["name"].(string)
		s.tr.Detail.ToolCalls = append(s.tr.Detail.ToolCalls, n)
	}
	if look != nil && len(calls) == 0 && finishReason(body) == "stop" && out != "" {
		s.store(look, u.model, out, s.tr.PromptTokens, s.tr.OutputTokens, s.tr.CostMicro)
	}
	if s.team.PIIRestore && s.red.Found() {
		if t, ok := msg["content"].(string); ok {
			msg["content"] = s.red.Restore(t)
		}
		for _, tc := range calls {
			t, _ := tc.(map[string]any)
			f, _ := t["function"].(map[string]any)
			if a, ok := f["arguments"].(string); ok {
				f["arguments"] = s.red.Restore(a)
			}
		}
	}
	if s.tr.Stream { // a schema request that asked for a stream
		s.replay(msg, finishReason(body), body["usage"], u.model.ID, c.req)
		return
	}
	core.WriteJSON(s.w, 200, body)
}

func finishReason(body map[string]any) string {
	ch, _ := body["choices"].([]any)
	if len(ch) == 0 {
		return ""
	}
	c, _ := ch[0].(map[string]any)
	f, _ := c["finish_reason"].(string)
	return f
}

// repair asks once more, showing the model what was wrong.
func (s *reqState) repair(ctx context.Context, c call, bad, why string, schema *guard.Schema) (string, *core.Model, map[string]any) {
	msgs, _ := c.req["messages"].([]any)
	fix := "Your previous reply was rejected: " + why + "\nReply again with only the corrected JSON, no code fences and no explanation."
	if schema.Raw != nil {
		fix += "\nIt must match this JSON schema: " + string(schema.Raw)
	}
	req := map[string]any{}
	for k, v := range c.req {
		req[k] = v
	}
	req["messages"] = append(append([]any{}, msgs...), map[string]any{"role": "assistant", "content": bad}, map[string]any{"role": "user", "content": fix})
	c.req = req
	t0 := time.Now()
	u, perr := s.g.execute(ctx, c, &s.tr.Detail.Attempts)
	s.upstreamMS += msSince(t0)
	if perr != nil {
		return "", nil, nil
	}
	defer u.close()
	s.bill(u.model, req, u.body, content(u.body))
	text, err := schema.Validate(content(u.body))
	if err != nil {
		return "", nil, nil
	}
	return text, u.model, u.body
}

type sse struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newSSE(w http.ResponseWriter) *sse {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	return &sse{w, http.NewResponseController(w)}
}

func (e *sse) send(v any) error {
	b, ok := v.([]byte)
	if !ok {
		b, _ = json.Marshal(v)
	}
	if _, err := e.w.Write(append(append([]byte("data: "), b...), '\n', '\n')); err != nil {
		return err
	}
	return e.rc.Flush()
}

func chunk(id, model string, delta map[string]any, finish any) map[string]any {
	return map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
}

func wantsUsage(req map[string]any) bool {
	o, _ := req["stream_options"].(map[string]any)
	v, _ := o["include_usage"].(bool)
	return v
}

// replay sends a complete message as a stream.
func (s *reqState) replay(msg map[string]any, finish string, use any, model string, req map[string]any) {
	out, id := newSSE(s.w), "chatcmpl-"+s.tr.ID
	delta := map[string]any{"role": "assistant"}
	if calls, _ := msg["tool_calls"].([]any); len(calls) > 0 {
		for i, c := range calls {
			if m, ok := c.(map[string]any); ok {
				m["index"] = i
			}
		}
		delta["tool_calls"] = calls
	}
	out.send(chunk(id, model, delta, nil))
	text, _ := msg["content"].(string)
	words := strings.SplitAfter(text, " ")
	for i := 0; i < len(words); i += 8 {
		if part := strings.Join(words[i:min(i+8, len(words))], ""); part != "" {
			out.send(chunk(id, model, map[string]any{"content": part}, nil))
		}
	}
	out.send(chunk(id, model, map[string]any{}, finish))
	if wantsUsage(req) {
		out.send(map[string]any{"id": id, "object": "chat.completion.chunk", "model": model, "choices": []any{}, "usage": use})
	}
	out.send([]byte("[DONE]"))
}

// relay forwards a provider stream, restoring placeholders and counting tokens.
func (s *reqState) relay(ctx context.Context, u *upstream, req map[string]any, look *cache.Lookup) {
	out := newSSE(s.w)
	restore := s.team.PIIRestore && s.red.Found()
	restorers := map[string]*guard.StreamRestorer{}
	rest := func(key, text string) string {
		if !restore {
			return text
		}
		if restorers[key] == nil {
			restorers[key] = &guard.StreamRestorer{R: s.red}
		}
		return restorers[key].Push(text)
	}
	var full strings.Builder
	var use map[string]any
	var finish, lastID string
	complete, includeUsage := false, wantsUsage(req)
	data, first := u.first, true
	var streamErr error
	var waited time.Duration
	for {
		var ev map[string]any
		if err := json.Unmarshal(data, &ev); err != nil {
			streamErr = err
			break
		}
		if ev["error"] != nil {
			streamErr = io.ErrUnexpectedEOF
			break
		}
		if first {
			s.tr.TTFTms, first = msSince(s.start), false
		}
		if id, ok := ev["id"].(string); ok {
			lastID = id
		}
		hasUsage := false
		if _, _, ok := usage(ev); ok {
			use, hasUsage = ev, true
		}
		delete(ev, "x_groq")
		if !includeUsage {
			delete(ev, "usage")
		}
		choices, _ := ev["choices"].([]any)
		for _, c := range choices {
			cm, _ := c.(map[string]any)
			d, _ := cm["delta"].(map[string]any)
			if f, ok := cm["finish_reason"].(string); ok && f != "" {
				finish = f
			}
			if t, ok := d["content"].(string); ok {
				full.WriteString(t)
				d["content"] = rest("content", t)
			}
			calls, _ := d["tool_calls"].([]any)
			for _, tc := range calls {
				t, _ := tc.(map[string]any)
				f, _ := t["function"].(map[string]any)
				if n, ok := f["name"].(string); ok && n != "" {
					s.tr.Detail.ToolCalls = append(s.tr.Detail.ToolCalls, n)
				}
				if a, ok := f["arguments"].(string); ok {
					idx, _ := t["index"].(float64)
					f["arguments"] = rest("tool"+string(rune('0'+int(idx))), a)
				}
			}
		}
		// A usage-only event is for us unless the caller asked for it.
		if len(choices) > 0 || includeUsage && hasUsage {
			if finish != "" {
				s.flushHeld(out, restorers, lastID, u.model.ID)
			}
			if err := out.send(ev); err != nil {
				streamErr = context.Canceled
				break
			}
		}
		t0 := time.Now()
		var err error
		data, err = u.stream.Next()
		waited += time.Since(t0)
		if u.idle != nil {
			u.idle.Reset(streamIdleMax)
		}
		if err == io.EOF {
			complete = true
			break
		}
		if err != nil {
			streamErr = err
			break
		}
	}
	s.upstreamMS += float64(waited.Microseconds()) / 1000

	// Some providers close without [DONE] after the finish reason.
	if !complete && finish != "" {
		complete = true
	}
	text := full.String()
	s.bill(u.model, req, orEmpty(use), text)
	s.tr.Detail.Output = core.Truncate(scrub(text), 500)
	switch {
	case ctx.Err() != nil:
		s.tr.Status, s.tr.ErrorCode = 499, "client_closed"
		return
	case !complete:
		s.tr.Status, s.tr.ErrorCode = 502, "stream_interrupted"
		if streamErr != nil {
			s.tr.Detail.Error = scrub(streamErr.Error())
		}
		s.g.breaker.Record(u.model.Target(), false, "stream_interrupted")
		out.send(map[string]any{"error": map[string]any{"message": "the provider stream was interrupted", "type": "api_error", "code": "stream_interrupted"}})
		return
	}
	s.flushHeld(out, restorers, lastID, u.model.ID)
	out.send([]byte("[DONE]"))
	if look != nil && finish == "stop" && len(s.tr.Detail.ToolCalls) == 0 && text != "" {
		s.store(look, u.model, text, s.tr.PromptTokens, s.tr.OutputTokens, s.tr.CostMicro)
	}
}

func (s *reqState) flushHeld(out *sse, r map[string]*guard.StreamRestorer, id, model string) {
	keys := make([]string, 0, len(r))
	for k := range r {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h := r[k].Flush()
		if h == "" {
			continue
		}
		delta := map[string]any{"content": h}
		if i, ok := strings.CutPrefix(k, "tool"); ok {
			delta = map[string]any{"tool_calls": []any{map[string]any{"index": int(i[0] - '0'), "function": map[string]any{"arguments": h}}}}
		}
		out.send(chunk(id, model, delta, nil))
	}
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func (s *reqState) serveCached(e *cache.Entry, req map[string]any, kind string) {
	s.tr.Provider, s.tr.Model, s.tr.SavedMicro = e.Provider, e.Model, e.CostMicro
	s.tr.Detail.Output = core.Truncate(scrub(e.Response), 500)
	h := s.w.Header()
	h.Set("X-Tomato-Cache", kind)
	h.Set("X-Tomato-Provider", e.Provider)
	h.Set("X-Tomato-Model", e.Provider+"/"+e.Model)
	use := map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	if s.tr.Stream {
		s.tr.TTFTms = msSince(s.start)
		s.replay(map[string]any{"content": e.Response}, "stop", use, e.Model, req)
		return
	}
	core.WriteJSON(s.w, 200, map[string]any{"id": "chatcmpl-" + s.tr.ID, "object": "chat.completion", "created": time.Now().Unix(), "model": e.Model,
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": e.Response}, "finish_reason": "stop"}},
		"usage":   use})
}

// store fills the cache off the hot path.
func (s *reqState) store(look *cache.Lookup, m *core.Model, text string, in, out int, cost int64) {
	s.g.bg.Add(1)
	go func() {
		defer s.g.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := s.g.cache.Put(ctx, look, cache.Entry{Response: text, Model: m.ID, Provider: m.Provider.Name, PromptTokens: in, OutputTokens: out, CostMicro: cost})
		if err != nil {
			slog.Warn("cache put", "err", err)
		}
	}()
}

// shadow replays the request against a candidate model and records how the two
// compare. The caller never waits for it and is not billed.
func (s *reqState) shadow(req map[string]any, route *store.Route, primary *core.Model) {
	cand := s.g.cat.Find(route.ShadowModel)
	if cand == nil || cand == primary || s.tr.Status != 200 {
		return
	}
	select {
	case s.g.shadows <- struct{}{}:
	default:
		return // too many in flight; shadow traffic is best effort
	}
	clone := map[string]any{}
	raw, _ := json.Marshal(req)
	_ = json.Unmarshal(raw, &clone)
	clone["stream"] = false
	tr, ptext, pcost := *s.tr, s.tr.Detail.Output, s.tr.CostMicro
	pms := int(msSince(s.start))
	s.g.bg.Add(1)
	go func() {
		defer s.g.bg.Done()
		defer func() { <-s.g.shadows }()
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		t0 := time.Now()
		u, perr := s.g.attempt(ctx, cand, call{req: clone, timeout: 40 * time.Second})
		ms := int(msSince(t0))
		var text, errText string
		var cost int64
		var sim float64
		if perr != nil {
			errText = scrub(perr.Error())
		} else {
			defer u.close()
			in, out, _ := usage(u.body)
			text, cost = core.Truncate(scrub(content(u.body)), 500), u.model.Cost(in, out)
			if s.g.embed != nil {
				a, e1 := s.g.embed.Embed(ptext)
				b, e2 := s.g.embed.Embed(text)
				if e1 == nil && e2 == nil {
					sim = embed.Cosine(a, b)
				}
			}
		}
		_, err := s.g.st.DB.Exec(ctx, `INSERT INTO shadow_results(trace_id,team_id,route,primary_model,candidate_model,primary_ms,candidate_ms,primary_micro,candidate_micro,similarity,primary_text,candidate_text,error)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, tr.ID, tr.TeamID, route.Name, primary.Target(), cand.Target(), pms, ms, pcost, cost, sim, ptext, text, errText)
		if err != nil {
			slog.Warn("shadow result", "err", err)
		}
	}()
}
