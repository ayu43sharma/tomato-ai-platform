// Package loadtest measures what the gateway adds on top of a provider. It runs
// the same streaming load directly against a provider and through the gateway
// and compares the two.
package loadtest

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type sample struct{ ttft, total float64 }

func Run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("loadtest", flag.ContinueOnError)
	gw := fs.String("gateway", "http://127.0.0.1:8080", "gateway base URL")
	direct := fs.String("direct", "http://127.0.0.1:9999/alpha/v1", "provider base URL (the mock)")
	key := fs.String("key", "", "gateway API key")
	model := fs.String("model", "mock-alpha/alpha-mini", "model sent to the gateway")
	upstream := fs.String("upstream-model", "alpha-mini", "model sent directly")
	n := fs.Int("concurrency", 50, "concurrent streams")
	total := fs.Int("requests", 500, "requests per side")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tr := &http.Transport{MaxIdleConns: 200, MaxIdleConnsPerHost: 200}
	client := &http.Client{Transport: tr, Timeout: time.Minute}

	one := func(url, auth, model string, i int) (sample, error) {
		body, _ := json.Marshal(map[string]any{"model": model, "stream": true, "messages": []any{map[string]any{"role": "user",
			"content": fmt.Sprintf("load test request %d: please describe the delivery status of this order in a sentence or two", i)}}})
		req, _ := http.NewRequestWithContext(ctx, "POST", url+"/chat/completions", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+auth)
		req.Header.Set("X-Tomato-Cache", "off")
		start := time.Now()
		res, err := client.Do(req)
		if err != nil {
			return sample{}, err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
			return sample{}, fmt.Errorf("status %d: %s", res.StatusCode, b)
		}
		var s sample
		done := false
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			line := sc.Text()
			if s.ttft == 0 && strings.HasPrefix(line, "data:") {
				s.ttft = float64(time.Since(start).Microseconds()) / 1000
			}
			done = done || line == "data: [DONE]"
		}
		s.total = float64(time.Since(start).Microseconds()) / 1000
		if !done {
			return s, fmt.Errorf("stream ended without [DONE]")
		}
		return s, sc.Err()
	}

	run := func(url, auth, model string) (out []sample, failed int, first error) {
		var mu sync.Mutex
		var wg sync.WaitGroup
		jobs := make(chan int)
		for range *n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					s, err := one(url, auth, model, i)
					mu.Lock()
					if err != nil {
						failed++
						if first == nil {
							first = err
						}
					} else {
						out = append(out, s)
					}
					mu.Unlock()
				}
			}()
		}
		for i := range *total {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		return
	}
	pctl := func(s []sample, p float64, f func(sample) float64) float64 {
		v := make([]float64, len(s))
		for i := range s {
			v[i] = f(s[i])
		}
		slices.Sort(v)
		if len(v) == 0 {
			return 0
		}
		return v[min(len(v)-1, int(p*float64(len(v))))]
	}
	ttft := func(s sample) float64 { return s.ttft }
	tot := func(s sample) float64 { return s.total }

	d, df, derr := run(*direct, "mock", *upstream)
	g, gf, gerr := run(*gw+"/v1", *key, *model)
	if df > 0 {
		fmt.Println("direct errors:", df, derr)
	}
	if gf > 0 {
		fmt.Println("gateway errors:", gf, gerr)
	}
	fmt.Printf("%d requests, %d concurrent streams\n", *total, *n)
	fmt.Printf("%-22s %10s %10s %8s\n", "", "direct", "gateway", "added")
	for _, row := range []struct {
		name string
		p    float64
		f    func(sample) float64
	}{{"first chunk p50 (ms)", .5, ttft}, {"first chunk p95 (ms)", .95, ttft}, {"full stream p50 (ms)", .5, tot}, {"full stream p95 (ms)", .95, tot}} {
		a, b := pctl(d, row.p, row.f), pctl(g, row.p, row.f)
		fmt.Printf("%-22s %10.1f %10.1f %8.1f\n", row.name, a, b, b-a)
	}
	fmt.Printf("errors: direct %d, gateway %d\n", df, gf)
	return nil
}
