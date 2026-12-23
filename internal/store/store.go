// Package store is the Postgres layer: control-plane config, the usage ledger
// and the trace store.
package store

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tomato/internal/core"
)

//go:embed schema.sql
var schema string

type Store struct{ DB *pgxpool.Pool }

var ErrNotFound = errors.New("not found")

func Open(ctx context.Context, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(core.Env("DATABASE_URL", "postgres://postgres@localhost:5432/tomato"))
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = maxConns
	// Idle connections are dropped quickly so a serverless Postgres can suspend.
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = 60 * time.Second
	cfg.HealthCheckPeriod = 5 * time.Minute
	// Works behind transaction poolers such as Neon's.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	for i := 0; ; i++ {
		if err = db.Ping(ctx); err == nil {
			return &Store{db}, nil
		}
		if i >= 30 {
			return nil, fmt.Errorf("postgres: %w", err)
		}
		time.Sleep(time.Second)
	}
}

// Migrate applies the idempotent schema under a lock, so any number of
// services can start at once.
func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(724001)"); err != nil {
			return err
		}
		_, err := tx.Conn().PgConn().Exec(ctx, schema).ReadAll()
		return err
	})
}

type Team struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Kind           string    `json:"kind"`
	Policy         string    `json:"policy"`
	RPM            *int      `json:"rpm"`
	BudgetMicro    *int64    `json:"-"`
	BudgetINR      *float64  `json:"budget_inr"`
	TokenBudget    *int64    `json:"token_budget"`
	BlockedTopics  []string  `json:"blocked_topics"`
	CacheEnabled   bool      `json:"cache_enabled"`
	CacheThreshold float64   `json:"cache_threshold"`
	CacheTTL       int       `json:"cache_ttl_s"`
	PIIRestore     bool      `json:"pii_restore"`
	CreatedAt      time.Time `json:"created_at"`

	Routes map[string]*Route `json:"routes,omitempty"`
	Keys   []Key             `json:"keys,omitempty"`
}

type Key struct {
	ID        string     `json:"id"`
	TeamID    string     `json:"team_id"`
	Hash      string     `json:"-"`
	Prefix    string     `json:"prefix"`
	Name      string     `json:"name"`
	RPM       *int       `json:"rpm"`
	RevokedAt *time.Time `json:"revoked_at"`
	CreatedAt time.Time  `json:"created_at"`
}

type Route struct {
	TeamID          string   `json:"team_id"`
	Name            string   `json:"name"`
	Policy          string   `json:"policy"`
	Models          []string `json:"models"`
	TimeoutMS       int      `json:"timeout_ms"`
	ShadowModel     string   `json:"shadow_model"`
	ShadowPct       int      `json:"shadow_pct"`
	ABModel         string   `json:"ab_model"`
	ABPromptVersion int      `json:"ab_prompt_version"`
	ABPct           int      `json:"ab_pct"`
}

var Policies = []string{"cheapest", "fastest", "best"}

const teamCols = `id,name,kind,policy,rpm,budget_micro,token_budget,blocked_topics,cache_enabled,cache_threshold,cache_ttl_s,pii_restore,created_at`

func scanTeam(r pgx.Row) (*Team, error) {
	t := &Team{Routes: map[string]*Route{}}
	err := r.Scan(&t.ID, &t.Name, &t.Kind, &t.Policy, &t.RPM, &t.BudgetMicro, &t.TokenBudget, &t.BlockedTopics,
		&t.CacheEnabled, &t.CacheThreshold, &t.CacheTTL, &t.PIIRestore, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if t.BudgetMicro != nil {
		v := core.ToINR(*t.BudgetMicro)
		t.BudgetINR = &v
	}
	return t, err
}

// Teams loads every team with its routes and keys. id "" means all.
func (s *Store) Teams(ctx context.Context, id string) ([]*Team, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+teamCols+` FROM teams WHERE $1='' OR id=$1 ORDER BY created_at`, id)
	if err != nil {
		return nil, err
	}
	var out []*Team
	byID := map[string]*Team{}
	for rows.Next() {
		t, err := scanTeam(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
		byID[t.ID] = t
	}
	if rows.Close(); rows.Err() != nil {
		return nil, rows.Err()
	}
	rows, err = s.DB.Query(ctx, `SELECT team_id,name,policy,models,timeout_ms,shadow_model,shadow_pct,ab_model,ab_prompt_version,ab_pct
		FROM routes WHERE $1='' OR team_id=$1`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		r := &Route{}
		if err := rows.Scan(&r.TeamID, &r.Name, &r.Policy, &r.Models, &r.TimeoutMS, &r.ShadowModel, &r.ShadowPct, &r.ABModel, &r.ABPromptVersion, &r.ABPct); err != nil {
			rows.Close()
			return nil, err
		}
		if t := byID[r.TeamID]; t != nil {
			t.Routes[r.Name] = r
		}
	}
	if rows.Close(); rows.Err() != nil {
		return nil, rows.Err()
	}
	rows, err = s.DB.Query(ctx, `SELECT id,team_id,hash,prefix,name,rpm,revoked_at,created_at FROM api_keys WHERE $1='' OR team_id=$1 ORDER BY created_at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k.ID, &k.TeamID, &k.Hash, &k.Prefix, &k.Name, &k.RPM, &k.RevokedAt, &k.CreatedAt); err != nil {
			return nil, err
		}
		if t := byID[k.TeamID]; t != nil {
			t.Keys = append(t.Keys, k)
		}
	}
	return out, rows.Err()
}

func (s *Store) TeamIDByKeyHash(ctx context.Context, hash string) (string, error) {
	var id string
	err := s.DB.QueryRow(ctx, `SELECT team_id FROM api_keys WHERE hash=$1`, hash).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

func (t *Team) Validate() error {
	if t.Name == "" {
		return errors.New("name is required")
	}
	if !slices.Contains(Policies, t.Policy) {
		return fmt.Errorf("policy must be one of %v", Policies)
	}
	if t.RPM != nil && *t.RPM < 0 || t.BudgetINR != nil && *t.BudgetINR < 0 || t.TokenBudget != nil && *t.TokenBudget < 0 {
		return errors.New("limits must not be negative")
	}
	if t.CacheThreshold < 0.5 || t.CacheThreshold > 1 {
		return errors.New("cache_threshold must be between 0.5 and 1")
	}
	if t.CacheTTL < 1 {
		return errors.New("cache_ttl_s must be at least 1")
	}
	return nil
}

func NewTeam(name string) *Team {
	return &Team{ID: core.NewID("team"), Name: name, Kind: "team", Policy: "cheapest", BlockedTopics: []string{},
		CacheEnabled: true, CacheThreshold: 0.86, CacheTTL: 3600}
}

func (s *Store) SaveTeam(ctx context.Context, t *Team) error {
	if err := t.Validate(); err != nil {
		return err
	}
	t.BudgetMicro = nil
	if t.BudgetINR != nil {
		v := core.FromINR(*t.BudgetINR)
		t.BudgetMicro = &v
	}
	if t.BlockedTopics == nil {
		t.BlockedTopics = []string{}
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO teams(id,name,kind,policy,rpm,budget_micro,token_budget,blocked_topics,cache_enabled,cache_threshold,cache_ttl_s,pii_restore)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT(id) DO UPDATE SET name=$2,policy=$4,rpm=$5,budget_micro=$6,token_budget=$7,blocked_topics=$8,cache_enabled=$9,cache_threshold=$10,cache_ttl_s=$11,pii_restore=$12`,
		t.ID, t.Name, t.Kind, t.Policy, t.RPM, t.BudgetMicro, t.TokenBudget, t.BlockedTopics, t.CacheEnabled, t.CacheThreshold, t.CacheTTL, t.PIIRestore)
	return err
}

// AddKey stores a hashed key. Re-adding the same key is a no-op.
func (s *Store) AddKey(ctx context.Context, teamID, name, plain string, rpm *int) (*Key, error) {
	k := &Key{ID: core.NewID("key"), TeamID: teamID, Name: name, RPM: rpm, Prefix: plain[:min(len(plain), 12)] + "…", CreatedAt: time.Now()}
	_, err := s.DB.Exec(ctx, `INSERT INTO api_keys(id,team_id,hash,prefix,name,rpm) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(hash) DO NOTHING`,
		k.ID, teamID, core.HashKey(plain), k.Prefix, name, rpm)
	return k, err
}

func (s *Store) SaveRoute(ctx context.Context, r *Route) error {
	if r.Name == "" {
		return errors.New("route name is required")
	}
	if !slices.Contains(Policies, r.Policy) {
		return fmt.Errorf("policy must be one of %v", Policies)
	}
	if r.TimeoutMS == 0 {
		r.TimeoutMS = 20000
	}
	if r.TimeoutMS < 500 || r.TimeoutMS > 60000 {
		return errors.New("timeout_ms must be between 500 and 60000")
	}
	for _, p := range []int{r.ShadowPct, r.ABPct} {
		if p < 0 || p > 100 {
			return errors.New("percentages must be between 0 and 100")
		}
	}
	if r.Models == nil {
		r.Models = []string{}
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO routes(team_id,name,policy,models,timeout_ms,shadow_model,shadow_pct,ab_model,ab_prompt_version,ab_pct)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT(team_id,name) DO UPDATE SET policy=$3,models=$4,timeout_ms=$5,shadow_model=$6,shadow_pct=$7,ab_model=$8,ab_prompt_version=$9,ab_pct=$10`,
		r.TeamID, r.Name, r.Policy, r.Models, r.TimeoutMS, r.ShadowModel, r.ShadowPct, r.ABModel, r.ABPromptVersion, r.ABPct)
	return err
}

// MonthUsage rebuilds a team's month-to-date counters from the ledger. It is
// used when Redis has no counter yet (first request, or Redis was wiped).
func (s *Store) MonthUsage(ctx context.Context, teamID string, now time.Time) (micro, tokens int64, err error) {
	n := now.In(core.IST)
	first := fmt.Sprintf("%04d-%02d-01", n.Year(), n.Month())
	err = s.DB.QueryRow(ctx, `SELECT coalesce(sum(cost_micro),0)::bigint, coalesce(sum(prompt_tokens+completion_tokens),0)::bigint
		FROM usage_daily WHERE team_id=$1 AND day >= $2::text::date`, teamID, first).Scan(&micro, &tokens)
	return
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type PromptVersion struct {
	Prompt    string    `json:"prompt"`
	Version   int       `json:"version"`
	Messages  []Message `json:"messages"`
	Variables []string  `json:"variables"`
	Notes     string    `json:"notes"`
	CreatedAt time.Time `json:"created_at"`
}

type Prompt struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Active      int              `json:"active_version"`
	Versions    []*PromptVersion `json:"versions"`
}

func (p *Prompt) Get(v int) *PromptVersion {
	for _, x := range p.Versions {
		if x.Version == v {
			return x
		}
	}
	return nil
}

func (s *Store) Prompts(ctx context.Context) (map[string]*Prompt, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.name,p.description,p.active_version,v.version,v.messages,v.variables,v.notes,v.created_at
		FROM prompts p JOIN prompt_versions v ON v.prompt=p.name ORDER BY p.name, v.version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*Prompt{}
	for rows.Next() {
		var p Prompt
		var v PromptVersion
		var msgs []byte
		if err := rows.Scan(&p.Name, &p.Description, &p.Active, &v.Version, &msgs, &v.Variables, &v.Notes, &v.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(msgs, &v.Messages); err != nil {
			return nil, err
		}
		v.Prompt = p.Name
		if out[p.Name] == nil {
			out[p.Name] = &p
		}
		out[p.Name].Versions = append(out[p.Name].Versions, &v)
	}
	return out, rows.Err()
}

var VarRe = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

func ExtractVars(msgs []Message) []string {
	out := []string{}
	for _, m := range msgs {
		for _, g := range VarRe.FindAllStringSubmatch(m.Content, -1) {
			if !slices.Contains(out, g[1]) {
				out = append(out, g[1])
			}
		}
	}
	return out
}

// AddPromptVersion appends an immutable version. The first version of a new
// prompt becomes active; later ones wait for an explicit promotion.
func (s *Store) AddPromptVersion(ctx context.Context, name, desc, notes string, msgs []Message) (int, error) {
	if name == "" || len(msgs) == 0 {
		return 0, errors.New("name and messages are required")
	}
	for _, m := range msgs {
		if m.Role != "system" && m.Role != "user" && m.Role != "assistant" {
			return 0, fmt.Errorf("invalid role %q", m.Role)
		}
	}
	raw, _ := json.Marshal(msgs)
	var v int
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO prompts(name,description) VALUES($1,$2) ON CONFLICT(name) DO UPDATE SET description=CASE WHEN $2='' THEN prompts.description ELSE $2 END`, name, desc); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version),0)+1 FROM prompt_versions WHERE prompt=$1`, name).Scan(&v); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO prompt_versions(prompt,version,messages,variables,notes) VALUES($1,$2,$3::text::jsonb,$4,$5)`, name, v, string(raw), ExtractVars(msgs), notes)
		return err
	})
	return v, err
}

func (s *Store) Promote(ctx context.Context, name string, version int, actor, evalRun string) (from int, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM prompt_versions WHERE prompt=$1 AND version=$2)`, name, version).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if err := tx.QueryRow(ctx, `SELECT active_version FROM prompts WHERE name=$1 FOR UPDATE`, name).Scan(&from); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE prompts SET active_version=$2 WHERE name=$1`, name, version); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO promotions(prompt,from_version,to_version,actor,eval_run) VALUES($1,$2,$3,$4,$5)`, name, from, version, actor, evalRun)
		return err
	})
	return
}
