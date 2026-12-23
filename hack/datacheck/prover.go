package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/juliorenner/osrm-operator/internal/serving"
)

const (
	// userAgent is deliberately generic: the request carries no personal or project
	// detail.
	userAgent      = "route-check-generator/1.0"
	requestTimeout = 30 * time.Second
	retryPause     = 15 * time.Second
	maxAttempts    = 4
)

// proof is what the router said about one pair: its code, the route length, and
// where the two points snapped to.
type proof struct {
	Code     string  `json:"code"`
	Distance float64 `json:"distance"`
	Snapped  []point `json:"snapped"`
}

// prover asks the router the exact request the startup probe will make, at most once
// per interval, and remembers every answer.
type prover struct {
	baseURL   string
	interval  time.Duration
	cachePath string
	cache     map[string]proof
	client    *http.Client
	last      time.Time
}

func newProver(baseURL string, interval time.Duration, cachePath string) (*prover, error) {
	p := &prover{baseURL: baseURL, interval: interval, cachePath: cachePath,
		cache: map[string]proof{}, client: &http.Client{Timeout: requestTimeout}}
	if err := readJSON(cachePath, &p.cache); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return p, nil
}

func (p *prover) prove(from, to point) (proof, error) {
	path := serving.RouteCheckPath([2][2]float64{{from.Lon, from.Lat}, {to.Lon, to.Lat}})
	if cached, ok := p.cache[path]; ok {
		return cached, nil
	}
	var lastErr error
	for range maxAttempts {
		pr, retry, err := p.ask(path)
		if err == nil {
			p.cache[path] = pr
			return pr, nil
		}
		lastErr = err
		if !retry {
			break
		}
		time.Sleep(retryPause)
	}
	return proof{}, lastErr
}

// ask sends one request. A 200 or a 400 is an answer (OSRM reports NoSegment and
// NoRoute as 400); a 429 or a 5xx is worth retrying; anything else is an error.
func (p *prover) ask(path string) (pr proof, retry bool, err error) {
	if wait := p.interval - time.Since(p.last); wait > 0 {
		time.Sleep(wait)
	}
	p.last = time.Now()

	req, err := http.NewRequest(http.MethodGet, p.baseURL+path, nil)
	if err != nil {
		return proof{}, false, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := p.client.Do(req)
	if err != nil {
		return proof{}, true, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return proof{}, true, err
	}
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest:
		pr, err := parseAnswer(body)
		return pr, false, err
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError:
		return proof{}, true, fmt.Errorf("router answered %d", resp.StatusCode)
	default:
		return proof{}, false, fmt.Errorf("router answered %d", resp.StatusCode)
	}
}

func parseAnswer(body []byte) (proof, error) {
	var answer struct {
		Code   string `json:"code"`
		Routes []struct {
			Distance float64 `json:"distance"`
		} `json:"routes"`
		Waypoints []struct {
			Location [2]float64 `json:"location"`
		} `json:"waypoints"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return proof{}, fmt.Errorf("parsing the router's answer: %w", err)
	}
	pr := proof{Code: answer.Code}
	if len(answer.Routes) > 0 {
		pr.Distance = answer.Routes[0].Distance
	}
	for _, w := range answer.Waypoints {
		pr.Snapped = append(pr.Snapped, point{Lon: w.Location[0], Lat: w.Location[1]})
	}
	return pr, nil
}

func (p *prover) saveCache() error {
	raw, err := json.Marshal(p.cache)
	if err != nil {
		return err
	}
	return os.WriteFile(p.cachePath, raw, 0o600)
}
