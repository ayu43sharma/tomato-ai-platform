// Package core holds the small pieces every service shares: env access, ids,
// money and the model catalogue.
package core

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// IST is the business timezone: budgets reset and "yesterday" is computed here.
var IST = time.FixedZone("IST", 5*3600+1800)

func Env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func EnvInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return def
}

func EnvBool(k string) bool {
	v := strings.ToLower(os.Getenv(k))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func RandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func NewID(prefix string) string { return prefix + "_" + RandHex(12) }

// NewAPIKey returns a team key. Only its hash is ever stored.
func NewAPIKey() string { return "tmt_" + RandHex(24) }

func HashKey(k string) string {
	s := sha256.Sum256([]byte(k))
	return hex.EncodeToString(s[:])
}

// SystemKey derives the key an internal service (agent, evals, shadow) uses to
// call the gateway, so no plaintext key has to be stored or passed around.
func SystemKey(name string) string {
	m := hmac.New(sha256.New, []byte(InternalSecret()))
	m.Write([]byte("system-key:" + name))
	return "tmt_sys_" + hex.EncodeToString(m.Sum(nil))[:40]
}

// InternalSecret authenticates service-to-service calls.
func InternalSecret() string {
	if s := os.Getenv("INTERNAL_SECRET"); s != "" {
		return s
	}
	slog.Error("INTERNAL_SECRET is not set")
	os.Exit(1)
	return ""
}

// Micro is an amount in millionths of a rupee. Integers keep the ledger exact:
// one small request costs about ₹0.003, far below a paisa.
type Micro = int64

func ToINR(m Micro) float64   { return float64(m) / 1e6 }
func FromINR(r float64) Micro { return Micro(math.Round(r * 1e6)) }

type Model struct {
	ID       string         `json:"id"`
	In       float64        `json:"in"`
	Out      float64        `json:"out"`
	Quality  float64        `json:"quality"`
	TTFTms   float64        `json:"ttft_ms"`
	Tools    bool           `json:"tools"`
	Vision   bool           `json:"vision"`
	Headroom int            `json:"headroom"` // extra output tokens for hidden reasoning
	Defaults map[string]any `json:"defaults"`

	Provider *Provider `json:"-"`
	rate     float64
}

type Provider struct {
	Name              string            `json:"name"`
	BaseURL           string            `json:"base_url"`
	KeyEnv            string            `json:"key_env"`
	DropParams        []string          `json:"drop_params"`
	RenameParams      map[string]string `json:"rename_params"`
	ThoughtSignatures bool              `json:"thought_signatures"`
	Models            []*Model          `json:"models"`
	Key               string            `json:"-"`
}

type Catalog struct {
	USDINR    float64     `json:"usd_inr"`
	Providers []*Provider `json:"providers"`
}

// Target is the fully qualified name used in policies, traces and headers.
func (m *Model) Target() string { return m.Provider.Name + "/" + m.ID }

// Cost converts token counts into micro-rupees, rounding up so that usage is
// never recorded as free.
func (m *Model) Cost(in, out int) Micro {
	usd := (float64(in)*m.In + float64(out)*m.Out) / 1e6
	return Micro(math.Ceil(usd * m.rate * 1e6))
}

// LoadCatalog reads the model catalogue and keeps only providers whose API key
// is configured.
func LoadCatalog() (*Catalog, error) {
	path := Env("CATALOG", "config/catalog.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseCatalog([]byte(os.Expand(string(raw), func(k string) string { return os.Getenv(k) })))
}

func ParseCatalog(raw []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	if v, err := strconv.ParseFloat(os.Getenv("USD_INR"), 64); err == nil && v > 0 {
		c.USDINR = v
	}
	var live []*Provider
	for _, p := range c.Providers {
		p.Key = strings.TrimSpace(os.Getenv(p.KeyEnv))
		if p.Key == "" {
			continue
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		for _, m := range p.Models {
			m.Provider, m.rate = p, c.USDINR
		}
		live = append(live, p)
	}
	c.Providers = live
	return &c, nil
}

func (c *Catalog) Models() []*Model {
	var out []*Model
	for _, p := range c.Providers {
		out = append(out, p.Models...)
	}
	return out
}

// Find resolves "provider/model" or a bare model id. nil means unknown, which
// callers treat as "route by the team's policy".
func (c *Catalog) Find(name string) *Model {
	for _, m := range c.Models() {
		if m.Target() == name || m.ID == name {
			return m
		}
	}
	return nil
}

func (c *Catalog) ProviderNames() []string {
	out := []string{}
	for _, p := range c.Providers {
		out = append(out, p.Name)
	}
	return out
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError sends an OpenAI-shaped error so existing SDKs parse it.
func WriteError(w http.ResponseWriter, status int, typ, code, msg string) {
	WriteJSON(w, status, map[string]any{"error": map[string]any{
		"message": msg, "type": typ, "code": code, "param": nil,
	}})
}

func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
