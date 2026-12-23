package gateway

import (
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"

	"tomato/internal/core"
	"tomato/internal/store"
)

// latencies keeps a moving average of time-to-first-token per target, so that
// "fastest" follows what providers are doing now.
type latencies struct {
	mu sync.RWMutex
	m  map[string]float64
}

func (l *latencies) observe(target string, ms float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if old, ok := l.m[target]; ok {
		ms = old*0.8 + ms*0.2
	}
	l.m[target] = ms
}

func (l *latencies) get(m *core.Model) float64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if v, ok := l.m[m.Target()]; ok {
		return v
	}
	return m.TTFTms
}

type needs struct{ tools, vision bool }

// plan returns the models to try, best first. The first entry of each provider
// comes before any second model of the same provider, so a provider outage
// costs one hop, not several.
func (g *Gateway) plan(route *store.Route, pinned *core.Model, n needs) []*core.Model {
	var pool []*core.Model
	all := g.cat.Models()
	for _, m := range all {
		if n.tools && !m.Tools || n.vision && !m.Vision {
			continue
		}
		if len(route.Models) > 0 && !slices.ContainsFunc(route.Models, func(s string) bool { return s == m.ID || s == m.Target() }) {
			continue
		}
		pool = append(pool, m)
	}
	if len(pool) == 0 { // a stale allow-list must not take the team down
		pool = all
	}
	cost := func(m *core.Model) float64 { return m.In*3 + m.Out }
	sort.SliceStable(pool, func(i, j int) bool {
		a, b := pool[i], pool[j]
		switch route.Policy {
		case "fastest":
			return g.lat.get(a) < g.lat.get(b)
		case "best":
			return a.Quality > b.Quality
		default:
			return cost(a) < cost(b)
		}
	})
	if pinned != nil {
		rest := slices.DeleteFunc(slices.Clone(all), func(m *core.Model) bool { return m == pinned || n.tools && !m.Tools })
		// Fall back to the models closest in quality to the one asked for.
		sort.SliceStable(rest, func(i, j int) bool {
			return abs(rest[i].Quality-pinned.Quality) < abs(rest[j].Quality-pinned.Quality)
		})
		pool = append([]*core.Model{pinned}, rest...)
	}
	var first, later []*core.Model
	seen := map[*core.Provider]bool{}
	for _, m := range pool {
		if seen[m.Provider] {
			later = append(later, m)
		} else {
			seen[m.Provider] = true
			first = append(first, m)
		}
	}
	return append(first, later...)
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// routeFor picks the team's route by the X-Tomato-Route header or the model
// name "route:<name>", falling back to the team default.
func routeFor(t *store.Team, header, model string) *store.Route {
	name := header
	if n, ok := strings.CutPrefix(model, "route:"); ok {
		name = n
	}
	if name == "" {
		name = "default"
	}
	if r := t.Routes[name]; r != nil {
		return r
	}
	r := &store.Route{Name: "default", Policy: t.Policy, TimeoutMS: 20000}
	if d := t.Routes["default"]; d != nil {
		return d
	}
	// "cheapest", "fastest" and "best" work as route names without being set up.
	if slices.Contains(store.Policies, name) {
		r.Name, r.Policy = name, name
	}
	return r
}

func pct(p int) bool { return p > 0 && rand.IntN(100) < p }
