// Package agent is the Tomato refund-resolution agent, the reference app. It
// reaches models only through the gateway, with a team key like any other app.
//
// The model decides what to say and which tool to call. Money rules are
// enforced here in code, so no prompt injection can pay out more than policy
// allows.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tomato/internal/core"
	"tomato/internal/guard"
	"tomato/internal/store"
)

type Agent struct {
	ST         *store.Store
	GatewayURL string
}

const (
	autoLimitINR = 500
	maxSteps     = 6
)

var client = &http.Client{Timeout: 100 * time.Second}

var reasons = []string{"not_delivered", "late_delivery", "cold_food", "missing_item", "wrong_item", "quality_issue"}

type Order struct {
	ID         string     `json:"order_id"`
	Customer   string     `json:"customer"`
	Phone      string     `json:"phone"`
	Restaurant string     `json:"restaurant"`
	Items      []LineItem `json:"items"`
	Amount     int        `json:"amount_inr"`
	Status     string     `json:"status"`
	PlacedAt   time.Time  `json:"placed_at"`
	Delivered  *time.Time `json:"delivered_at"`
	Promised   int        `json:"promised_minutes"`
	Refunded   int        `json:"refunded_inr"`
}

type LineItem struct {
	Name  string `json:"name"`
	Price int    `json:"price_inr"`
}

func (a *Agent) order(ctx context.Context, id string) (*Order, error) {
	o := &Order{}
	var items []byte
	err := a.ST.DB.QueryRow(ctx, `SELECT o.id,o.customer,o.phone,o.restaurant,o.items,o.amount_inr,o.status,o.placed_at,o.delivered_at,o.promised_min,coalesce(r.amount_inr,0)
		FROM orders o LEFT JOIN refunds r ON r.order_id=o.id WHERE o.id=$1`, strings.ToUpper(strings.TrimSpace(id))).
		Scan(&o.ID, &o.Customer, &o.Phone, &o.Restaurant, &items, &o.Amount, &o.Status, &o.PlacedAt, &o.Delivered, &o.Promised, &o.Refunded)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("no order with that id")
	}
	if err != nil {
		return nil, err
	}
	return o, json.Unmarshal(items, &o.Items)
}

type Ruling struct {
	Eligible      bool   `json:"eligible"`
	MaxINR        int    `json:"max_refund_inr"`
	NeedsApproval bool   `json:"needs_human_approval"`
	Why           string `json:"why"`
}

// Policy is the refund rule book.
func Policy(o *Order, reason, item string) Ruling {
	deny := func(why string) Ruling { return Ruling{Why: why} }
	allow := func(amount int, why string) Ruling {
		return Ruling{Eligible: true, MaxINR: amount, NeedsApproval: amount > autoLimitINR, Why: why}
	}
	if o.Refunded > 0 {
		return deny("this order already has a refund")
	}
	lateBy := 0
	if o.Delivered != nil {
		lateBy = int(o.Delivered.Sub(o.PlacedAt).Minutes()) - o.Promised
	}
	switch reason {
	case "not_delivered":
		if o.Status == "delivered" {
			return deny("our records show the order was delivered; escalate to a human")
		}
		if o.Status == "cancelled" || time.Since(o.PlacedAt) > time.Duration(o.Promised+30)*time.Minute {
			return allow(o.Amount, "order never arrived: full refund")
		}
		return deny("the order is still within its delivery window")
	case "late_delivery":
		if o.Delivered == nil || lateBy <= 15 {
			return deny("delivery was not more than 15 minutes late")
		}
		if lateBy > 45 {
			return allow(o.Amount/2, "more than 45 minutes late: 50% refund")
		}
		return allow(o.Amount/5, "more than 15 minutes late: 20% refund")
	}
	if o.Status != "delivered" || o.Delivered == nil {
		return deny("food complaints apply only to delivered orders")
	}
	if time.Since(*o.Delivered) > 24*time.Hour {
		return deny("complaints must be raised within 24 hours of delivery")
	}
	switch reason {
	case "cold_food", "quality_issue":
		return allow(o.Amount/2, "food quality complaint: up to 50% refund")
	case "missing_item", "wrong_item":
		for _, it := range o.Items {
			if item != "" && strings.Contains(strings.ToLower(it.Name), strings.ToLower(item)) {
				return allow(it.Price, "refund of the affected item: "+it.Name)
			}
		}
		return deny("say which item on the order was affected")
	}
	return deny("unknown reason")
}

func fnTool(name, desc string, props map[string]any, req ...string) map[string]any {
	return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": desc,
		"parameters": map[string]any{"type": "object", "properties": props, "required": req}}}
}

var (
	str   = map[string]any{"type": "string"}
	why   = map[string]any{"type": "string", "enum": reasons}
	tools = []any{
		fnTool("get_order", "Look up one order by its id (format TMT-1234).", map[string]any{"order_id": str}, "order_id"),
		fnTool("find_orders", "List a customer's recent orders by phone number.", map[string]any{"phone": str}, "phone"),
		fnTool("check_refund_policy", "Check what may be refunded for a complaint. Always call before issue_refund.",
			map[string]any{"order_id": str, "reason": why, "item": str}, "order_id", "reason"),
		fnTool("issue_refund", "Issue the refund the policy allows.",
			map[string]any{"order_id": str, "reason": why, "item": str, "amount_inr": map[string]any{"type": "integer"}}, "order_id", "reason", "amount_inr"),
	}
)

type args struct {
	OrderID string `json:"order_id"`
	Phone   string `json:"phone"`
	Reason  string `json:"reason"`
	Item    string `json:"item"`
	Amount  int    `json:"amount_inr"`
}

func (a *Agent) runTool(ctx context.Context, session, name, raw string) any {
	fail := func(msg string) any { return map[string]any{"error": msg} }
	var in args
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return fail("arguments were not valid JSON")
	}
	if name == "find_orders" {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, in.Phone)
		if len(digits) < 10 {
			return fail("need a 10 digit phone number")
		}
		rows, err := a.ST.DB.Query(ctx, `SELECT id FROM orders WHERE right(regexp_replace(phone,'\D','','g'),10)=$1 ORDER BY placed_at DESC LIMIT 5`, digits[len(digits)-10:])
		if err != nil {
			return fail("lookup failed")
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fail("lookup failed")
		}
		out := []*Order{}
		for _, id := range ids {
			if o, err := a.order(ctx, id); err == nil {
				out = append(out, o)
			}
		}
		return map[string]any{"orders": out}
	}
	o, err := a.order(ctx, in.OrderID)
	if err != nil {
		return fail(err.Error())
	}
	switch name {
	case "get_order":
		return o
	case "check_refund_policy":
		return Policy(o, in.Reason, in.Item)
	case "issue_refund":
		p := Policy(o, in.Reason, in.Item)
		if !p.Eligible {
			return fail("refused: " + p.Why)
		}
		if in.Amount <= 0 || in.Amount > p.MaxINR {
			return fail(fmt.Sprintf("refused: amount must be between 1 and %d rupees", p.MaxINR))
		}
		status := "issued"
		if in.Amount > autoLimitINR {
			status = "pending_approval"
		}
		id := core.NewID("ref")
		tag, err := a.ST.DB.Exec(ctx, `INSERT INTO refunds(id,order_id,amount_inr,reason,status,session) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(order_id) DO NOTHING`,
			id, o.ID, in.Amount, in.Reason, status, session)
		if err != nil || tag.RowsAffected() == 0 {
			return fail("refused: this order already has a refund")
		}
		return map[string]any{"refund_id": id, "status": status, "amount_inr": in.Amount}
	}
	return fail("unknown tool")
}

type Step struct {
	Tool   string `json:"tool"`
	Args   string `json:"args"`
	Result any    `json:"result"`
}

type Reply struct {
	Session string   `json:"session"`
	Text    string   `json:"reply"`
	Steps   []Step   `json:"steps"`
	Traces  []string `json:"trace_ids"`
}

type message = map[string]any

// Turn takes one customer message and runs the tool loop until the model
// answers in words.
func (a *Agent) Turn(ctx context.Context, session, text string) (*Reply, error) {
	if session == "" {
		session = core.NewID("ses")
	}
	var history []message
	var raw []byte
	err := a.ST.DB.QueryRow(ctx, `SELECT messages FROM agent_sessions WHERE id=$1`, session).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	_ = json.Unmarshal(raw, &history)
	if len(history) > 30 {
		return nil, errors.New("this chat is long; please start a new one")
	}
	history = append(history, message{"role": "user", "content": text})
	out := &Reply{Session: session, Steps: []Step{}, Traces: []string{}}
	for range maxSteps {
		msg, trace, err := a.complete(ctx, session, history)
		if trace != "" {
			out.Traces = append(out.Traces, trace)
		}
		if err != nil {
			return out, err
		}
		history = append(history, msg)
		calls, _ := msg["tool_calls"].([]any)
		if len(calls) == 0 {
			out.Text, _ = msg["content"].(string)
			break
		}
		for _, c := range calls {
			call, _ := c.(map[string]any)
			fn, _ := call["function"].(map[string]any)
			name, _ := fn["name"].(string)
			argsRaw, _ := fn["arguments"].(string)
			result := a.runTool(ctx, session, name, argsRaw)
			b, _ := json.Marshal(result)
			history = append(history, message{"role": "tool", "tool_call_id": call["id"], "content": string(b)})
			out.Steps = append(out.Steps, Step{Tool: name, Args: guard.Scrub(argsRaw), Result: json.RawMessage(guard.Scrub(string(b)))})
		}
	}
	if out.Text == "" {
		out.Text = "I could not finish this. I am passing you to a human colleague."
	}
	// What is stored has no personal data in it.
	for _, m := range history {
		if s, ok := m["content"].(string); ok {
			m["content"] = guard.Scrub(s)
		}
	}
	stored, _ := json.Marshal(history)
	if _, err := a.ST.DB.Exec(ctx, `INSERT INTO agent_sessions(id,messages) VALUES($1,$2::text::jsonb) ON CONFLICT(id) DO UPDATE SET messages=$2::text::jsonb, updated_at=now()`, session, string(stored)); err != nil {
		slog.Warn("save agent session", "err", err)
	}
	return out, nil
}

func (a *Agent) complete(ctx context.Context, session string, history []message) (message, string, error) {
	body, _ := json.Marshal(map[string]any{"model": "auto", "temperature": 0.2, "max_tokens": 600, "tools": tools, "messages": history,
		"prompt": map[string]any{"name": "refund-agent", "variables": map[string]any{"today": time.Now().In(core.IST).Format("2 January 2006, 3:04 PM IST")}}})
	req, err := http.NewRequestWithContext(ctx, "POST", a.GatewayURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+core.SystemKey("agent"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tomato-Session", session)
	req.Header.Set("X-Tomato-Kind", "agent")
	res, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("gateway unreachable: %w", err)
	}
	defer res.Body.Close()
	trace := res.Header.Get("X-Tomato-Trace-Id")
	var r struct {
		Choices []struct {
			Message message `json:"message"`
		} `json:"choices"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&r); err != nil {
		return nil, trace, errors.New("unreadable gateway response")
	}
	if res.StatusCode != 200 || len(r.Choices) == 0 {
		return nil, trace, &GatewayError{res.StatusCode, r.Error.Message}
	}
	return r.Choices[0].Message, trace, nil
}

type GatewayError struct {
	Status  int
	Message string
}

func (e *GatewayError) Error() string { return e.Message }

func (a *Agent) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/agent/chat", a.chat)
	mux.HandleFunc("GET /api/agent/orders", a.orders)
	mux.HandleFunc("POST /api/agent/reset", func(w http.ResponseWriter, r *http.Request) {
		if err := a.Seed(r.Context()); err != nil {
			core.WriteError(w, 500, "api_error", "reset", "could not reset the demo data")
			return
		}
		core.WriteJSON(w, 200, map[string]any{"ok": true})
	})
}

func (a *Agent) chat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Session string `json:"session"`
		Message string `json:"message"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in) != nil || strings.TrimSpace(in.Message) == "" || len(in.Message) > 2000 || len(in.Session) > 64 {
		core.WriteError(w, 400, "invalid_request_error", "invalid", "send {\"message\": \"…\"} up to 2000 characters")
		return
	}
	out, err := a.Turn(r.Context(), in.Session, in.Message)
	if err != nil {
		var ge *GatewayError
		if errors.As(err, &ge) {
			core.WriteError(w, ge.Status, "api_error", "gateway", ge.Message)
			return
		}
		slog.Error("agent", "err", err)
		core.WriteError(w, 502, "api_error", "agent", err.Error())
		return
	}
	core.WriteJSON(w, 200, out)
}

func (a *Agent) orders(w http.ResponseWriter, r *http.Request) {
	rows, err := a.ST.DB.Query(r.Context(), `SELECT id FROM orders ORDER BY id`)
	if err != nil {
		core.WriteError(w, 500, "api_error", "store", "could not list orders")
		return
	}
	ids, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	out := []*Order{}
	for _, id := range ids {
		if o, err := a.order(r.Context(), id); err == nil {
			o.Phone = "hidden"
			out = append(out, o)
		}
	}
	core.WriteJSON(w, 200, map[string]any{"orders": out})
}
