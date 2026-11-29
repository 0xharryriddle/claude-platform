package main

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestParseConfigValid(t *testing.T) {
	data := `{"targets": [
	  {"name": "direct", "url": "http://127.0.0.1:8080", "key_env": "K", "models": ["a"]},
	  {"name": "local", "url": "http://127.0.0.1:8000", "models": ["b", "c"]}]}`
	ts, err := parseConfig([]byte(data), env(map[string]string{"K": "secret"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 2 || ts[0].Name != "direct" || ts[0].key != "secret" || ts[1].key != "" {
		t.Fatalf("got %+v", ts)
	}
	if ts[0].base.Host != "127.0.0.1:8080" || ts[0].client == nil || len(ts[1].Models) != 2 {
		t.Fatalf("got %+v", ts[0])
	}
}

func TestParseConfigWithCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, pemBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	data := `{"targets": [{"name": "edge", "url": "` + srv.URL + `", "ca_file": "` + ca + `", "models": ["m"]}]}`
	ts, err := parseConfig([]byte(data), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts[0].client.Get(srv.URL)
	if err != nil {
		t.Fatalf("the target's client must trust the CA file: %v", err)
	}
	resp.Body.Close()
	bad := filepath.Join(t.TempDir(), "bad.pem")
	os.WriteFile(bad, []byte("not a pem"), 0o644)
	if _, err := parseConfig([]byte(`{"targets": [{"name": "e", "url": "https://x", "ca_file": "`+bad+`"}]}`), env(nil)); err == nil {
		t.Fatal("a CA file without certificates must be rejected")
	}
}

func TestParseConfigRejects(t *testing.T) {
	cases := map[string]struct{ data, want string }{
		"duplicate name": {`{"targets": [{"name": "a", "url": "http://x"}, {"name": "a", "url": "http://y"}]}`, `"a"`},
		"bad url":        {`{"targets": [{"name": "b", "url": "::"}]}`, `"b"`},
		"not http":       {`{"targets": [{"name": "f", "url": "ftp://x"}]}`, `"f"`},
		"missing ca":     {`{"targets": [{"name": "c", "url": "https://x", "ca_file": "/nope.pem"}]}`, `"c"`},
		"unset key env":  {`{"targets": [{"name": "d", "url": "http://x", "key_env": "K"}]}`, `"d"`},
		"no name":        {`{"targets": [{"url": "http://x"}]}`, `name`},
		"empty list":     {`{"targets": []}`, `no targets`},
		"not json":       {`{`, `config`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(c.data), env(nil))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %s", err, c.want)
			}
		})
	}
}
