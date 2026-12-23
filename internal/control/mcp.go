package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"tomato/internal/core"
)

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props}
}

var period = map[string]any{"type": "string", "enum": []string{"today", "yesterday", "last_7_days", "this_month"}, "description": "Calendar period in IST"}

var mcpTools = []mcpTool{
	{"top_spending_teams", "Which teams spent the most on LLM calls in a period (₹, requests, tokens).", obj(map[string]any{"period": period, "limit": map[string]any{"type": "integer"}})},
	{"platform_health", "Request count, p50/p95 latency, error rate, fallbacks, cache hits and spend for the last N hours.", obj(map[string]any{"hours": map[string]any{"type": "integer"}})},
	{"recent_errors", "The latest failed requests with team, provider and error code.", obj(map[string]any{"limit": map[string]any{"type": "integer"}})},
	{"live_prompts", "Which version of every registered prompt is live, and when it was last promoted.", obj(map[string]any{})},
}

func days(p string) (from, to string) {
	now := time.Now().In(core.IST)
	f := func(t time.Time) string { return t.Format("2006-01-02") }
	switch p {
	case "yesterday":
		return f(now.AddDate(0, 0, -1)), f(now.AddDate(0, 0, -1))
	case "last_7_days":
		return f(now.AddDate(0, 0, -6)), f(now)
	case "this_month":
		return f(now.AddDate(0, 0, 1-now.Day())), f(now)
	}
	return f(now), f(now)
}

func (c *Control) callTool(ctx context.Context, name string, args map[string]any) (any, error) {
	num := func(k string, def, hi int) int {
		if v, ok := args[k].(float64); ok && v >= 1 {
			return min(int(v), hi)
		}
		return def
	}
	switch name {
	case "top_spending_teams":
		p, _ := args["period"].(string)
		if p == "" {
			p = "yesterday"
		}
		from, to := days(p)
		rows, err := c.query(ctx, `SELECT coalesce(t.name,u.team_id) AS team, (sum(u.cost_micro)/1e6)::float8 AS spend_inr, sum(u.requests)::int AS requests,
			sum(u.prompt_tokens+u.completion_tokens)::bigint AS tokens FROM usage_daily u LEFT JOIN teams t ON t.id=u.team_id
			WHERE u.day BETWEEN $1::text::date AND $2::text::date GROUP BY 1 ORDER BY 2 DESC LIMIT $3`, from, to, num("limit", 5, 50))
		return map[string]any{"period": p, "from": from, "to": to, "teams": rows}, err
	case "platform_health":
		h := num("hours", 24, 744)
		rows, err := c.query(ctx, `SELECT `+stats+` FROM traces WHERE at > now() - make_interval(hours => $1)`, h)
		if err != nil {
			return nil, err
		}
		return map[string]any{"hours": h, "stats": rows[0]}, nil
	case "recent_errors":
		return c.query(ctx, `SELECT x.at, coalesce(t.name,x.team_id) AS team, x.provider, x.model, x.status, x.error_code, x.id AS trace_id
			FROM traces x LEFT JOIN teams t ON t.id=x.team_id WHERE x.status>=400 ORDER BY x.at DESC LIMIT $1`, num("limit", 10, 50))
	case "live_prompts":
		return c.query(ctx, `SELECT p.name, p.active_version, (SELECT max(at) FROM promotions WHERE prompt=p.name) AS promoted_at FROM prompts p ORDER BY 1`)
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}

// mcp is a stateless Model Context Protocol server over streamable HTTP.
func (c *Control) mcp(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name    string         `json:"name"`
			Args    map[string]any `json:"arguments"`
			Version string         `json:"protocolVersion"`
		} `json:"params"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.ID == nil { // notification
		w.WriteHeader(202)
		return
	}
	reply := func(result any) {
		core.WriteJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": in.ID, "result": result})
	}
	switch in.Method {
	case "initialize":
		v := in.Params.Version
		if v == "" {
			v = "2025-06-18"
		}
		reply(map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "tomato-ai-platform", "version": "1.0.0"}})
	case "ping":
		reply(map[string]any{})
	case "tools/list":
		reply(map[string]any{"tools": mcpTools})
	case "tools/call":
		out, err := c.callTool(r.Context(), in.Params.Name, in.Params.Args)
		text, _ := json.Marshal(out)
		if err != nil {
			text = []byte(err.Error())
		}
		reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}, "isError": err != nil})
	default:
		core.WriteJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": in.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
	}
}
