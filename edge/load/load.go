// Package load drives requests at the edge and counts what a client sees:
// successes, HTTP errors, streams that broke before message_stop, and
// connection errors, with latency percentiles and the backend distribution.
package load

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Options of one run. Requests > 0 sends that many in total; otherwise the run
// lasts Duration.
type Options struct {
	URL         string
	CAFile      string
	Concurrency int
	Requests    int
	Duration    time.Duration
	Stream      bool
	MaxTokens   int
	BodyBytes   int
}

// Percentiles of a latency distribution.
type Percentiles struct{ P50, P99, Max, Mean time.Duration }

// Result of a run.
type Result struct {
	OK, HTTPErrors, Broken, ConnErrors int
	TTFB, Total                        Percentiles
	Backends                           map[string]int // by x-backend
	L7s                                map[string]int // by x-l7
	BrokenL7s                          map[string]int // broken streams by x-l7
}

type outcome int

const (
	ok outcome = iota
	httpError
	broken
	connError
)

type sample struct {
	out         outcome
	ttfb, total time.Duration
	backend, l7 string
}

// Run sends requests with Concurrency workers, each with its own connection
// (so the load spreads over L4 flows), and aggregates the results.
func Run(ctx context.Context, o Options) Result {
	o.Concurrency = max(o.Concurrency, 1)
	body := requestBody(o)
	var tlsConf *tls.Config
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err == nil {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(pem)
			tlsConf = &tls.Config{RootCAs: pool}
		}
	}
	if o.Requests <= 0 && o.Duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Duration)
		defer cancel()
	}
	jobs := make(chan struct{})
	go func() {
		defer close(jobs)
		for i := 0; o.Requests <= 0 || i < o.Requests; i++ {
			select {
			case jobs <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}()
	var (
		mu      sync.Mutex
		samples []sample
		wg      sync.WaitGroup
	)
	for range o.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConf, ForceAttemptHTTP2: true}}
			defer client.CloseIdleConnections()
			for range jobs {
				s := one(context.WithoutCancel(ctx), client, o.URL, body, o.Stream)
				mu.Lock()
				samples = append(samples, s)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return aggregate(samples)
}

func requestBody(o Options) []byte {
	content := "hello"
	if o.BodyBytes > len(content) {
		content = strings.Repeat("x", o.BodyBytes)
	}
	b, _ := json.Marshal(map[string]any{
		"model": "fake-model", "max_tokens": o.MaxTokens, "stream": o.Stream,
		"messages": []map[string]string{{"role": "user", "content": content}},
	})
	return b
}

func one(ctx context.Context, c *http.Client, url string, body []byte, stream bool) sample {
	start := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(url, "/")+"/v1/messages", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return sample{out: connError}
	}
	defer resp.Body.Close()
	s := sample{backend: resp.Header.Get("x-backend"), l7: resp.Header.Get("x-l7")}
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		s.out = httpError
		return s
	}
	r := bufio.NewReader(resp.Body)
	if _, err := r.Peek(1); err != nil {
		s.out = broken
		return s
	}
	s.ttfb = time.Since(start)
	if stream {
		s.out = broken
		for {
			line, err := r.ReadString('\n')
			if strings.TrimSpace(line) == "event: message_stop" {
				s.out = ok
			}
			if err != nil {
				break
			}
		}
	} else if _, err := io.Copy(io.Discard, r); err != nil {
		s.out = broken
	}
	s.total = time.Since(start)
	return s
}

func aggregate(samples []sample) Result {
	res := Result{Backends: map[string]int{}, L7s: map[string]int{}, BrokenL7s: map[string]int{}}
	var ttfb, total []time.Duration
	for _, s := range samples {
		switch s.out {
		case ok:
			res.OK++
			ttfb = append(ttfb, s.ttfb)
			total = append(total, s.total)
		case httpError:
			res.HTTPErrors++
		case broken:
			res.Broken++
			if s.l7 != "" {
				res.BrokenL7s[s.l7]++
			}
		case connError:
			res.ConnErrors++
		}
		if s.backend != "" {
			res.Backends[s.backend]++
		}
		if s.l7 != "" {
			res.L7s[s.l7]++
		}
	}
	res.TTFB, res.Total = percentiles(ttfb), percentiles(total)
	return res
}

func percentiles(d []time.Duration) Percentiles {
	if len(d) == 0 {
		return Percentiles{}
	}
	slices.Sort(d)
	at := func(q float64) time.Duration { return d[min(len(d)-1, int(q*float64(len(d))))] }
	var sum time.Duration
	for _, x := range d {
		sum += x
	}
	return Percentiles{P50: at(0.50), P99: at(0.99), Max: d[len(d)-1], Mean: sum / time.Duration(len(d))}
}

// JSON renders the result as one line for lab/results.jsonl.
func (r Result) JSON(label string) []byte {
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	b, _ := json.Marshal(map[string]any{
		"label": label, "ok": r.OK, "http_errors": r.HTTPErrors, "broken": r.Broken, "conn_errors": r.ConnErrors,
		"ttfb_p50_ms": ms(r.TTFB.P50), "ttfb_p99_ms": ms(r.TTFB.P99),
		"total_p50_ms": ms(r.Total.P50), "total_p99_ms": ms(r.Total.P99), "total_max_ms": ms(r.Total.Max), "total_mean_ms": ms(r.Total.Mean),
		"backends": r.Backends, "l7s": r.L7s, "broken_l7s": r.BrokenL7s,
	})
	return b
}
