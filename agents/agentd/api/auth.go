package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"platform/agents/shared/platformpb"
)

var ErrInvalidKey = errors.New("invalid API key")

// Verifier maps an API key to its org, or ErrInvalidKey. Other errors mean
// the check itself failed (503).
type Verifier interface {
	Verify(ctx context.Context, apiKey string) (orgID string, err error)
}

// DevKeys replaces the auth service in tests and scripted demos.
type DevKeys map[string]string

func (d DevKeys) Verify(_ context.Context, key string) (string, error) {
	if org, ok := d[key]; ok {
		return org, nil
	}
	return "", ErrInvalidKey
}

// ParseDevKeys reads "key=org,key2=org2".
func ParseDevKeys(s string) (DevKeys, error) {
	d := DevKeys{}
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("dev key %q: want key=org", kv)
		}
		d[k] = v
	}
	return d, nil
}

func sha(key string) []byte {
	h := sha256.Sum256([]byte(key))
	return h[:]
}

type cached struct {
	org     string
	valid   bool
	expires time.Time
}

// GRPCVerifier asks the Messages API Layer's auth service (VerifyKey with the
// key's SHA-256), caching answers 60 s and rejections 30 s.
type GRPCVerifier struct {
	client platformpb.AuthClient
	mu     sync.Mutex
	cache  map[[32]byte]cached
	now    func() time.Time
}

func NewGRPCVerifier(addr string) (*GRPCVerifier, error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	return &GRPCVerifier{client: platformpb.NewAuthClient(conn), cache: map[[32]byte]cached{}, now: time.Now}, nil
}

func (v *GRPCVerifier) Verify(ctx context.Context, key string) (string, error) {
	h := sha256.Sum256([]byte(key))
	v.mu.Lock()
	c, ok := v.cache[h]
	v.mu.Unlock()
	if !ok || !v.now().Before(c.expires) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		resp, err := v.client.VerifyKey(ctx, &platformpb.VerifyKeyRequest{KeySha256: h[:]})
		if err != nil {
			return "", fmt.Errorf("auth service: %w", err)
		}
		ttl := 30 * time.Second
		if resp.Valid {
			ttl = 60 * time.Second
		}
		c = cached{org: resp.OrgId, valid: resp.Valid, expires: v.now().Add(ttl)}
		v.mu.Lock()
		v.cache[h] = c // ponytail: unbounded cache, add eviction if key churn ever matters
		v.mu.Unlock()
	}
	if !c.valid {
		return "", ErrInvalidKey
	}
	return c.org, nil
}

func apiKey(r *http.Request) string {
	if k := r.Header.Get("x-api-key"); k != "" {
		return k
	}
	k, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return k
}
