package gateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"tomato/internal/store"
)

// ConfigChannel carries a Redis message whenever the control plane changes
// something, so gateways drop their cached copy at once.
const ConfigChannel = "tomato:config"

const configTTL = 5 * time.Second

// configCache keeps team and prompt config in memory so the hot path does not
// query Postgres per request. If Postgres is down, the last known copy is used.
type configCache struct {
	st *store.Store

	mu      sync.Mutex
	keys    map[string]keyEntry
	prompts map[string]*store.Prompt
	pAt     time.Time
}

type keyEntry struct {
	team *store.Team // nil: unknown key
	key  store.Key
	at   time.Time
}

func (c *configCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for h, e := range c.keys {
		e.at = time.Time{}
		c.keys[h] = e
	}
	c.pAt = time.Time{}
}

func (c *configCache) byHash(ctx context.Context, hash string) (*store.Team, store.Key, error) {
	c.mu.Lock()
	e, ok := c.keys[hash]
	c.mu.Unlock()
	if ok && time.Since(e.at) < configTTL {
		return e.team, e.key, nil
	}
	fresh := keyEntry{at: time.Now()}
	id, err := c.st.TeamIDByKeyHash(ctx, hash)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		if ok {
			return e.team, e.key, nil
		}
		return nil, store.Key{}, err
	default:
		teams, err := c.st.Teams(ctx, id)
		if err != nil {
			if ok {
				return e.team, e.key, nil
			}
			return nil, store.Key{}, err
		}
		for _, t := range teams {
			for _, k := range t.Keys {
				if k.Hash == hash && k.RevokedAt == nil {
					fresh.team, fresh.key = t, k
				}
			}
		}
	}
	c.mu.Lock()
	if len(c.keys) > 20000 { // guessing random keys must not grow memory
		c.keys = map[string]keyEntry{}
	}
	c.keys[hash] = fresh
	c.mu.Unlock()
	return fresh.team, fresh.key, nil
}

func (c *configCache) prompt(ctx context.Context, name string) (*store.Prompt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prompts == nil || time.Since(c.pAt) >= configTTL || c.prompts[name] == nil {
		p, err := c.st.Prompts(ctx)
		if err == nil {
			c.prompts, c.pAt = p, time.Now()
		} else if c.prompts == nil {
			return nil, err
		}
	}
	return c.prompts[name], nil
}
