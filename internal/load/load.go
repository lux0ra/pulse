package load

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Options configures a fast, zero-bloat concurrent HTTP load check.
type Options struct {
	Method      string
	URL         string
	Headers     http.Header
	Body        []byte
	Requests    int
	Concurrency int
	Timeout     time.Duration
	Insecure    bool
	ProxyURL    string
}

// Report summarizes latency percentiles, throughput, and status distribution.
type Report struct {
	Total       int         `json:"total"`
	Succeeded   int         `json:"succeeded"`
	Errors      int         `json:"errors"`
	StatusCodes map[int]int `json:"status_codes"`
	DurationMs  int64       `json:"duration_ms"`
	RPS         float64     `json:"rps"`
	MinMs       float64     `json:"min_ms"`
	P50Ms       float64     `json:"p50_ms"`
	P95Ms       float64     `json:"p95_ms"`
	P99Ms       float64     `json:"p99_ms"`
	MaxMs       float64     `json:"max_ms"`
}

// Run executes Options.Requests across Options.Concurrency workers using pooled keep-alive connections.
func Run(ctx context.Context, opts Options) (*Report, error) {
	opts.URL = strings.TrimSpace(opts.URL)
	if opts.URL == "" {
		return nil, errors.New("load URL is required")
	}
	if !strings.Contains(opts.URL, "://") {
		opts.URL = "https://" + opts.URL
	}
	if opts.Requests <= 0 {
		opts.Requests = 50
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 5
	}
	if opts.Concurrency > opts.Requests {
		opts.Concurrency = opts.Requests
	}
	if opts.Method == "" {
		opts.Method = http.MethodGet
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}

	proxyFn := http.ProxyFromEnvironment
	if opts.ProxyURL != "" {
		ps := strings.TrimSpace(opts.ProxyURL)
		if !strings.Contains(ps, "://") {
			ps = "http://" + ps
		}
		pu, err := url.Parse(ps)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", err)
		}
		proxyFn = http.ProxyURL(pu)
	}
	tr := &http.Transport{
		Proxy: proxyFn,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        opts.Concurrency * 2,
		MaxIdleConnsPerHost: opts.Concurrency * 2,
		MaxConnsPerHost:     opts.Concurrency * 2,
		IdleConnTimeout:     30 * time.Second,
	}
	if opts.Insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}
	defer tr.CloseIdleConnections()

	hc := &http.Client{Transport: tr, Timeout: opts.Timeout}

	latencies := make([]float64, opts.Requests)
	hasLatency := make([]bool, opts.Requests)
	codes := make([]int, opts.Requests)
	var (
		nextIdx atomic.Int64
		errCnt  atomic.Int64
		okCnt   atomic.Int64
	)

	startAll := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < opts.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= opts.Requests {
					return
				}
				var body io.Reader
				if len(opts.Body) > 0 {
					body = bytes.NewReader(opts.Body)
				}
				req, err := http.NewRequestWithContext(ctx, opts.Method, opts.URL, body)
				if err != nil {
					errCnt.Add(1)
					continue
				}
				for k, vals := range opts.Headers {
					if strings.EqualFold(k, "Host") {
						if len(vals) > 0 {
							req.Host = vals[0]
						}
						continue
					}
					for _, v := range vals {
						req.Header.Add(k, v)
					}
				}
				if req.Header.Get("User-Agent") == "" {
					req.Header.Set("User-Agent", "pulse-load/1.0")
				}

				t0 := time.Now()
				resp, err := hc.Do(req)
				durMs := float64(time.Since(t0).Microseconds()) / 1000.0
				if err != nil {
					errCnt.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				codes[idx] = resp.StatusCode
				latencies[idx] = durMs
				hasLatency[idx] = true
				if resp.StatusCode >= 200 && resp.StatusCode < 400 {
					okCnt.Add(1)
				} else {
					errCnt.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	totalDur := time.Since(startAll)

	statusMap := make(map[int]int)
	validLat := make([]float64, 0, opts.Requests)
	for i := 0; i < opts.Requests; i++ {
		if codes[i] > 0 {
			statusMap[codes[i]]++
		}
		if hasLatency[i] {
			validLat = append(validLat, latencies[i])
		}
	}
	sort.Float64s(validLat)

	completed := int(okCnt.Load() + errCnt.Load())
	rps := 0.0
	if secs := totalDur.Seconds(); secs > 0 {
		rps = float64(completed) / secs
	}
	rep := &Report{
		Total:       completed,
		Succeeded:   int(okCnt.Load()),
		Errors:      int(errCnt.Load()),
		StatusCodes: statusMap,
		DurationMs:  totalDur.Milliseconds(),
		RPS:         rps,
		MinMs:       percentile(validLat, 0),
		P50Ms:       percentile(validLat, 50),
		P95Ms:       percentile(validLat, 95),
		P99Ms:       percentile(validLat, 99),
		MaxMs:       percentile(validLat, 100),
	}
	return rep, nil
}

// FormatOneLine renders a super compact 1-line report (~20 tokens) for AI agents.
func (r *Report) FormatOneLine() string {
	return fmt.Sprintf("load: %d reqs · %d ok · %d err · p50=%.1fms p95=%.1fms p99=%.1fms · %.0f rps (%dms)",
		r.Total, r.Succeeded, r.Errors, r.P50Ms, r.P95Ms, r.P99Ms, r.RPS, r.DurationMs)
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[len(sorted)-1]
	}
	// Nearest-rank ceiling percentile so small sample sizes don't underreport p95/p99.
	idx := int(math.Ceil(p/100.0*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
