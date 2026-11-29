package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

// TargetConfig is one upstream as written in the targets file.
type TargetConfig struct {
	Name   string   `json:"name"`
	URL    string   `json:"url"`
	CAFile string   `json:"ca_file"`
	KeyEnv string   `json:"key_env"`
	Models []string `json:"models"`
}

// target is a validated TargetConfig ready to proxy to.
type target struct {
	TargetConfig
	base   *url.URL
	key    string
	client *http.Client
}

// parseConfig reads the targets file and fails on anything that would only
// break later: a repeated name, a URL that is not http(s), an unreadable CA,
// a key variable that is not set.
func parseConfig(data []byte, getenv func(string) string) ([]*target, error) {
	var cfg struct {
		Targets []TargetConfig `json:"targets"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if len(cfg.Targets) == 0 {
		return nil, errors.New("config: no targets")
	}
	seen := map[string]bool{}
	var out []*target
	for _, tc := range cfg.Targets {
		if tc.Name == "" {
			return nil, errors.New("config: a target has no name")
		}
		if seen[tc.Name] {
			return nil, fmt.Errorf("config: target %q appears twice", tc.Name)
		}
		seen[tc.Name] = true
		t, err := buildTarget(tc, getenv)
		if err != nil {
			return nil, fmt.Errorf("config: target %q: %w", tc.Name, err)
		}
		out = append(out, t)
	}
	return out, nil
}

func buildTarget(tc TargetConfig, getenv func(string) string) (*target, error) {
	u, err := url.Parse(tc.URL)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("url %q must be http(s)://host", tc.URL)
	}
	t := &target{TargetConfig: tc, base: u}
	if tc.KeyEnv != "" {
		if t.key = getenv(tc.KeyEnv); t.key == "" {
			return nil, fmt.Errorf("environment variable %s is not set", tc.KeyEnv)
		}
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if tc.CAFile != "" {
		pem, err := os.ReadFile(tc.CAFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificate in %s", tc.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	t.client = &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
	}}
	return t, nil
}
