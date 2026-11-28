package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// ErrNoSecret: the org has no credential stored for the integration.
var ErrNoSecret = errors.New("no credential stored for this integration")

// SecretSource returns an org's credential for an integration.
type SecretSource interface {
	Token(ctx context.Context, orgID, integration string) (string, error)
}

type cached struct {
	token   string
	expires time.Time
}

// VaultClient reads credentials from the vault with the egress token and
// caches them briefly; errors are never cached.
type VaultClient struct {
	base, token string
	ttl         time.Duration
	http        *http.Client
	mu          sync.Mutex
	cache       map[string]cached
}

func NewVaultClient(baseURL, egressToken string, ttl time.Duration) *VaultClient {
	return &VaultClient{base: baseURL, token: egressToken, ttl: ttl,
		http: &http.Client{Timeout: 5 * time.Second}, cache: map[string]cached{}}
}

func (v *VaultClient) Token(ctx context.Context, orgID, integration string) (string, error) {
	key := orgID + "|" + integration
	v.mu.Lock()
	if c, ok := v.cache[key]; ok && time.Now().Before(c.expires) {
		v.mu.Unlock()
		return c.token, nil
	}
	v.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		v.base+"/secrets/"+url.PathEscape(orgID)+"/"+url.PathEscape(integration), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+v.token)
	resp, err := v.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("vault: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", ErrNoSecret
	default:
		return "", fmt.Errorf("vault: status %d", resp.StatusCode)
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Token == "" {
		return "", errors.New("vault: malformed response")
	}
	v.mu.Lock()
	v.cache[key] = cached{token: body.Token, expires: time.Now().Add(v.ttl)}
	v.mu.Unlock()
	return body.Token, nil
}

// InjectFrom sets the org's credential for hosts mapped to an integration,
// replacing whatever Authorization the sandbox sent. Any failure refuses the
// request (fail closed): it is never forwarded without its credential.
func InjectFrom(src SecretSource, integrations map[string]string) func(ctx context.Context, orgID, host string, out *http.Request) error {
	return func(ctx context.Context, orgID, host string, out *http.Request) error {
		integ, ok := integrations[host]
		if !ok {
			return nil
		}
		tok, err := src.Token(ctx, orgID, integ)
		if errors.Is(err, ErrNoSecret) {
			return &errRefused{status: http.StatusForbidden, decision: "denied_no_credential",
				msg: "no credential configured for " + integ}
		}
		if err != nil {
			return err // → 503 vault_unavailable
		}
		out.Header.Set("Authorization", "Bearer "+tok)
		return nil
	}
}
