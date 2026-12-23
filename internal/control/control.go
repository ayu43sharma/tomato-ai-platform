// Package control is the control plane: admin API, test hooks, reports and the
// web UI. It never sits on the request hot path.
package control

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"tomato/internal/core"
	"tomato/internal/gateway"
	"tomato/internal/limits"
	"tomato/internal/store"
	"tomato/internal/web"
	"tomato/internal/worker"
)

type Control struct {
	Cat *core.Catalog
	ST  *store.Store
	RDB *redis.Client
	// GatewayURL is where breaker state and cache flushes are fetched from.
	GatewayURL string
}

func (c *Control) Register(mux *http.ServeMux) {
	// Test hooks, only with the flag set.
	if core.EnvBool("ENABLE_TEST_HOOKS") {
		mux.HandleFunc("POST /api/eval/team", c.evalTeam)
		mux.HandleFunc("GET /api/eval/providers", func(w http.ResponseWriter, r *http.Request) {
			core.WriteJSON(w, 200, map[string]any{"providers": c.Cat.ProviderNames()})
		})
	}
	read := func(p string, h http.HandlerFunc) { mux.HandleFunc(p, c.guard(false, h)) }
	write := func(p string, h http.HandlerFunc) { mux.HandleFunc(p, c.guard(true, h)) }

	read("GET /api/me", c.me)
	read("GET /api/overview", c.overview)
	read("GET /api/traces", c.traces)
	read("GET /api/traces/{id}", c.trace)
	read("GET /api/teams", c.teams)
	read("GET /api/prompts", c.prompts)
	read("GET /api/datasets", c.datasets)
	read("GET /api/evals", c.evals)
	read("GET /api/evals/{id}", c.evalRun)
	read("GET /api/reports/shadow", c.shadowReport)
	read("GET /api/reports/ab", c.abReport)
	read("GET /api/breakers", c.breakers)

	write("POST /api/teams", c.saveTeam)
	write("PATCH /api/teams/{id}", c.saveTeam)
	write("POST /api/teams/{id}/keys", c.addKey)
	write("DELETE /api/keys/{id}", c.revokeKey)
	write("PUT /api/teams/{id}/routes/{name}", c.saveRoute)
	write("POST /api/teams/{id}/cache/flush", c.flush)
	write("POST /api/prompts/{name}/versions", c.addVersion)
	write("POST /api/prompts/{name}/promote", c.promote)
	write("PUT /api/datasets/{name}", c.saveDataset)
	write("POST /api/evals", c.startEval)

	mux.HandleFunc("POST /mcp", c.guard(false, c.mcp))

	static, _ := fs.Sub(web.FS, "static")
	mux.Handle("GET /", http.FileServerFS(static))
}

func (c *Control) isAdmin(r *http.Request) bool {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	admin := core.Env("ADMIN_TOKEN", "")
	return admin != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(admin)) == 1
}

// guard requires the admin token. With PUBLIC_DASHBOARD set, read-only views
// are open so a reviewer can look around; they hold no keys and no raw PII.
func (c *Control) guard(write bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !c.isAdmin(r) && (write || !core.EnvBool("PUBLIC_DASHBOARD")) {
			core.WriteError(w, 401, "authentication_error", "admin_token_required", "this action needs the admin token")
			return
		}
		h(w, r)
	}
}

func (c *Control) changed(r *http.Request) {
	if err := c.RDB.Publish(r.Context(), gateway.ConfigChannel, "changed").Err(); err != nil {
		slog.Warn("publish config change", "err", err)
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v)
	if err != nil && err != io.EOF {
		core.WriteError(w, 400, "invalid_request_error", "invalid_json", err.Error())
		return false
	}
	return true
}

func bad(w http.ResponseWriter, msg string) {
	core.WriteError(w, 400, "invalid_request_error", "invalid", msg)
}

func (c *Control) oops(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		core.WriteError(w, 404, "invalid_request_error", "not_found", "not found")
		return
	}
	slog.Error("control", "err", err)
	core.WriteError(w, 500, "api_error", "internal", "something went wrong")
}

// Defaults for test-hook teams when the caller sets no budget: the endpoint is
// public while the flag is on, and provider credit is real money.
const hookBudgetINR = 100

func (c *Control) evalTeam(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RPM    *int     `json:"rpm"`
		Budget *float64 `json:"budget_inr"`
		Topics []string `json:"blocked_topics"`
	}
	if !decode(w, r, &in) {
		return
	}
	minute := "tomato:hook:" + time.Now().Format("200601021504")
	n, err := c.RDB.Incr(r.Context(), minute).Result()
	if err == nil {
		c.RDB.Expire(r.Context(), minute, 2*time.Minute)
	}
	if n > int64(core.EnvInt("TEST_HOOK_TEAMS_PER_MINUTE", 60)) {
		core.WriteError(w, 429, "rate_limit_error", "rate_limit_exceeded", "too many test teams created, retry in a minute")
		return
	}
	t := store.NewTeam("eval-" + core.RandHex(3))
	t.RPM, t.BlockedTopics = in.RPM, in.Topics
	b := float64(core.EnvInt("TEST_HOOK_BUDGET_INR", hookBudgetINR))
	if in.Budget != nil {
		b = *in.Budget
	}
	t.BudgetINR = &b
	if err := c.ST.SaveTeam(r.Context(), t); err != nil {
		bad(w, err.Error())
		return
	}
	key := core.NewAPIKey()
	if _, err := c.ST.AddKey(r.Context(), t.ID, "default", key, nil); err != nil {
		c.oops(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"api_key": key, "team_id": t.ID})
}

func (c *Control) me(w http.ResponseWriter, r *http.Request) {
	core.WriteJSON(w, 200, map[string]any{"admin": c.isAdmin(r), "providers": c.Cat.ProviderNames(), "models": c.models(), "usd_inr": c.Cat.USDINR})
}

func (c *Control) models() []string {
	out := []string{}
	for _, m := range c.Cat.Models() {
		out = append(out, m.Target())
	}
	return out
}

func (c *Control) teams(w http.ResponseWriter, r *http.Request) {
	teams, err := c.ST.Teams(r.Context(), "")
	if err != nil {
		c.oops(w, err)
		return
	}
	lim := &limits.Limiter{RDB: c.RDB, Hydrate: func(_ contextT, id string) (int64, int64, error) { return c.ST.MonthUsage(r.Context(), id, time.Now()) }}
	type row struct {
		*store.Team
		SpentINR float64 `json:"spent_inr"`
		Tokens   int64   `json:"used_tokens"`
	}
	out := []row{}
	// Newest first, capped: the test hooks create many teams.
	slices.Reverse(teams)
	for i, t := range teams {
		if i >= 100 && t.Kind == "team" {
			continue
		}
		micro, tok, err := lim.Usage(r.Context(), t.ID, time.Now())
		if err != nil {
			c.oops(w, err)
			return
		}
		out = append(out, row{t, core.ToINR(micro), tok})
	}
	core.WriteJSON(w, 200, map[string]any{"teams": out, "total": len(teams)})
}

type teamInput struct {
	Name           *string   `json:"name"`
	Policy         *string   `json:"policy"`
	RPM            *int      `json:"rpm"`
	BudgetINR      *float64  `json:"budget_inr"`
	TokenBudget    *int64    `json:"token_budget"`
	BlockedTopics  *[]string `json:"blocked_topics"`
	CacheEnabled   *bool     `json:"cache_enabled"`
	CacheThreshold *float64  `json:"cache_threshold"`
	CacheTTL       *int      `json:"cache_ttl_s"`
	PIIRestore     *bool     `json:"pii_restore"`
	// Clear lists limits to remove: rpm, budget_inr, token_budget.
	Clear []string `json:"clear"`
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func (c *Control) saveTeam(w http.ResponseWriter, r *http.Request) {
	var in teamInput
	if !decode(w, r, &in) {
		return
	}
	t := store.NewTeam("")
	if id := r.PathValue("id"); id != "" {
		found, err := c.ST.Teams(r.Context(), id)
		if err != nil || len(found) == 0 {
			c.oops(w, cmpErr(err, store.ErrNotFound))
			return
		}
		t = found[0]
	}
	set(&t.Name, in.Name)
	set(&t.Policy, in.Policy)
	set(&t.CacheEnabled, in.CacheEnabled)
	set(&t.CacheThreshold, in.CacheThreshold)
	set(&t.CacheTTL, in.CacheTTL)
	set(&t.PIIRestore, in.PIIRestore)
	set(&t.BlockedTopics, in.BlockedTopics)
	if in.RPM != nil {
		t.RPM = in.RPM
	}
	if in.BudgetINR != nil {
		t.BudgetINR = in.BudgetINR
	}
	if in.TokenBudget != nil {
		t.TokenBudget = in.TokenBudget
	}
	for _, f := range in.Clear {
		switch f {
		case "rpm":
			t.RPM = nil
		case "budget_inr":
			t.BudgetINR = nil
		case "token_budget":
			t.TokenBudget = nil
		}
	}
	if err := c.ST.SaveTeam(r.Context(), t); err != nil {
		bad(w, err.Error())
		return
	}
	c.changed(r)
	core.WriteJSON(w, 200, t)
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func (c *Control) addKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
		RPM  *int   `json:"rpm"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Name == "" {
		in.Name = "default"
	}
	plain := core.NewAPIKey()
	k, err := c.ST.AddKey(r.Context(), r.PathValue("id"), in.Name, plain, in.RPM)
	if err != nil {
		bad(w, "unknown team or invalid key settings")
		return
	}
	c.changed(r)
	core.WriteJSON(w, 200, map[string]any{"api_key": plain, "key": k, "note": "shown once; only a hash is stored"})
}

func (c *Control) revokeKey(w http.ResponseWriter, r *http.Request) {
	tag, err := c.ST.DB.Exec(r.Context(), `UPDATE api_keys SET revoked_at=now() WHERE id=$1 AND revoked_at IS NULL`, r.PathValue("id"))
	if err != nil {
		c.oops(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		c.oops(w, store.ErrNotFound)
		return
	}
	c.changed(r)
	core.WriteJSON(w, 200, map[string]any{"ok": true})
}

func (c *Control) saveRoute(w http.ResponseWriter, r *http.Request) {
	rt := &store.Route{Policy: "cheapest"}
	if !decode(w, r, rt) {
		return
	}
	rt.TeamID, rt.Name = r.PathValue("id"), r.PathValue("name")
	for _, m := range append([]string{rt.ShadowModel, rt.ABModel}, rt.Models...) {
		if m != "" && c.Cat.Find(m) == nil {
			bad(w, "unknown model "+m)
			return
		}
	}
	if err := c.ST.SaveRoute(r.Context(), rt); err != nil {
		bad(w, err.Error())
		return
	}
	c.changed(r)
	core.WriteJSON(w, 200, rt)
}

func (c *Control) internalCall(r *http.Request, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(r.Context(), method, c.GatewayURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Internal-Secret", core.InternalSecret())
	return http.DefaultClient.Do(req)
}

func (c *Control) proxy(w http.ResponseWriter, r *http.Request, method, path string) {
	res, err := c.internalCall(r, method, path)
	if err != nil {
		c.oops(w, err)
		return
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.StatusCode)
	io.Copy(w, res.Body)
}

func (c *Control) breakers(w http.ResponseWriter, r *http.Request) {
	c.proxy(w, r, "GET", "/internal/breakers")
}

func (c *Control) flush(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if strings.ContainsAny(id, "*?[]:&#") {
		bad(w, "bad team id")
		return
	}
	c.proxy(w, r, "POST", "/internal/cache/flush?team_id="+id)
}

func (c *Control) prompts(w http.ResponseWriter, r *http.Request) {
	m, err := c.ST.Prompts(r.Context())
	if err != nil {
		c.oops(w, err)
		return
	}
	out := []*store.Prompt{}
	for _, p := range m {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *store.Prompt) int { return strings.Compare(a.Name, b.Name) })
	core.WriteJSON(w, 200, map[string]any{"prompts": out})
}

func (c *Control) addVersion(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Description string          `json:"description"`
		Notes       string          `json:"notes"`
		Messages    []store.Message `json:"messages"`
	}
	if !decode(w, r, &in) {
		return
	}
	v, err := c.ST.AddPromptVersion(r.Context(), r.PathValue("name"), in.Description, in.Notes, in.Messages)
	if err != nil {
		bad(w, err.Error())
		return
	}
	c.changed(r)
	core.WriteJSON(w, 200, map[string]any{"version": v})
}

func (c *Control) promote(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version int    `json:"version"`
		EvalRun string `json:"eval_run"`
	}
	if !decode(w, r, &in) {
		return
	}
	from, err := c.ST.Promote(r.Context(), r.PathValue("name"), in.Version, "admin", in.EvalRun)
	if err != nil {
		c.oops(w, err)
		return
	}
	c.changed(r)
	core.WriteJSON(w, 200, map[string]any{"prompt": r.PathValue("name"), "from_version": from, "active_version": in.Version})
}

func (c *Control) datasets(w http.ResponseWriter, r *http.Request) {
	c.rows(w, r, "datasets", `SELECT name, description, items, created_at FROM datasets ORDER BY name`)
}

func (c *Control) saveDataset(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Description string        `json:"description"`
		Items       []worker.Item `json:"items"`
	}
	if !decode(w, r, &in) {
		return
	}
	if len(in.Items) == 0 || len(in.Items) > 200 {
		bad(w, "items must hold 1 to 200 entries")
		return
	}
	raw, _ := json.Marshal(in.Items)
	if _, err := c.ST.DB.Exec(r.Context(), `INSERT INTO datasets(name,description,items) VALUES($1,$2,$3::text::jsonb) ON CONFLICT(name) DO UPDATE SET description=$2, items=$3::text::jsonb`,
		r.PathValue("name"), in.Description, string(raw)); err != nil {
		c.oops(w, err)
		return
	}
	core.WriteJSON(w, 200, map[string]any{"ok": true})
}

func (c *Control) startEval(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Prompt   string   `json:"prompt"`
		Versions []int    `json:"versions"`
		Models   []string `json:"models"`
		Dataset  string   `json:"dataset"`
	}
	if !decode(w, r, &in) {
		return
	}
	if len(in.Versions) < 1 || len(in.Versions) > 4 || len(in.Models) < 1 || len(in.Models) > 4 {
		bad(w, "give 1-4 versions and 1-4 models")
		return
	}
	for i, m := range in.Models {
		found := c.Cat.Find(m)
		if found == nil {
			bad(w, "unknown model "+m)
			return
		}
		in.Models[i] = found.Target()
	}
	prompts, err := c.ST.Prompts(r.Context())
	if err != nil {
		c.oops(w, err)
		return
	}
	p := prompts[in.Prompt]
	for _, v := range in.Versions {
		if p == nil || p.Get(v) == nil {
			bad(w, "unknown prompt or version")
			return
		}
	}
	var n int
	if err := c.ST.DB.QueryRow(r.Context(), `SELECT jsonb_array_length(items) FROM datasets WHERE name=$1`, in.Dataset).Scan(&n); err != nil {
		bad(w, "unknown dataset")
		return
	}
	id := core.NewID("run")
	if _, err := c.ST.DB.Exec(r.Context(), `INSERT INTO eval_runs(id,prompt,versions,models,dataset,total) VALUES($1,$2,$3,$4,$5,$6)`,
		id, in.Prompt, in.Versions, in.Models, in.Dataset, n*len(in.Versions)*len(in.Models)); err != nil {
		c.oops(w, err)
		return
	}
	c.RDB.LPush(r.Context(), worker.EvalWake, id)
	core.WriteJSON(w, 202, map[string]any{"id": id})
}
