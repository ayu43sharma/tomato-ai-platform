package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"tomato/internal/agent"
	"tomato/internal/control"
	"tomato/internal/core"
	"tomato/internal/embed"
	"tomato/internal/gateway"
	"tomato/internal/store"
	"tomato/internal/worker"
)

// Roles a process can take. "all" runs every service in one process, which is
// how the small hosted deployment works; docker-compose runs them apart.
const (
	All     = "all"
	Gateway = "gateway"
	Control = "control"
	Worker  = "worker"
)

type App struct {
	Handler http.Handler
	gw      *gateway.Gateway
	workers []func(context.Context)
}

// Build connects to Postgres and Redis and assembles the routes for a role.
// self is this process's own base URL.
func Build(ctx context.Context, role, self string) (*App, error) {
	core.InternalSecret()
	cat, err := core.LoadCatalog()
	if err != nil {
		return nil, err
	}
	if len(cat.Providers) == 0 {
		return nil, errors.New("no provider API key is set: set at least one of GROQ_API_KEY, GEMINI_API_KEY, MISTRAL_API_KEY")
	}
	if len(cat.Providers) < 2 {
		slog.Warn("only one provider is configured; fallback needs at least two")
	}
	slog.Info("providers", "names", strings.Join(cat.ProviderNames(), ","), "role", role)
	st, err := store.Open(ctx, int32(core.EnvInt("DB_MAX_CONNS", 10)))
	if err != nil {
		return nil, err
	}
	if err := st.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := Seed(ctx, st); err != nil {
		return nil, fmt.Errorf("seed: %w", err)
	}
	ro, err := redis.ParseURL(core.Env("REDIS_URL", "redis://localhost:6379/0"))
	if err != nil {
		return nil, err
	}
	ro.PoolSize = core.EnvInt("REDIS_POOL", 128)
	rdb := redis.NewClient(ro)
	for i := 0; ; i++ {
		if err = rdb.Ping(ctx).Err(); err == nil {
			break
		}
		if i >= 30 {
			return nil, fmt.Errorf("redis: %w", err)
		}
		time.Sleep(time.Second)
	}

	gwURL := core.Env("GATEWAY_URL", self)
	mux := http.NewServeMux()
	a := &App{}
	has := func(r string) bool { return role == All || role == r }
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		// Postgres is deliberately not probed: it would keep a serverless
		// database awake around the clock for no benefit.
		if err := rdb.Ping(c).Err(); err != nil {
			core.WriteJSON(w, 503, map[string]any{"ok": false})
			return
		}
		core.WriteJSON(w, 200, map[string]any{"ok": true, "role": role})
	})
	if has(Gateway) {
		e, err := embed.New()
		if err != nil {
			// The cache falls back to exact matching and topics to word lists.
			slog.Error("embeddings unavailable", "err", err)
			e = nil
		}
		a.gw = gateway.New(cat, st, rdb, e)
		a.gw.Register(mux)
		a.workers = append(a.workers, a.gw.Watch)
	}
	if has(Control) {
		(&control.Control{Cat: cat, ST: st, RDB: rdb, GatewayURL: gwURL}).Register(mux)
		(&agent.Agent{ST: st, GatewayURL: gwURL}).Register(mux)
	}
	if has(Worker) {
		tw := &worker.TraceWriter{RDB: rdb, ST: st, Consumer: core.Env("WORKER_NAME", "worker-1")}
		ev := &worker.EvalRunner{RDB: rdb, ST: st, GatewayURL: gwURL}
		a.workers = append(a.workers, func(c context.Context) { go tw.Run(c) }, func(c context.Context) { go ev.Run(c) })
	}
	a.Handler = mux
	return a, nil
}

// Start launches the background loops; they stop when ctx ends.
func (a *App) Start(ctx context.Context) {
	for _, w := range a.workers {
		w(ctx)
	}
}

func (a *App) Close() {
	if a.gw != nil {
		a.gw.Close()
	}
}
