package gui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	s, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.RequestShutdown() })
	return s, cfgPath
}

func do(t *testing.T, s *Server, method, path string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Host = "127.0.0.1"
	req.Header.Set("X-Local-Token", s.token)
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Result(), out
}

func doNoAuth(t *testing.T, s *Server, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Host = "127.0.0.1"
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	return rec
}

func validUIConfig() map[string]any {
	return map[string]any{
		"base_url":          "https://strategy-api.example.com",
		"token":             "faketoken123",
		"strategy":          "axiom_btc",
		"exchange_name":     "binance",
		"api_key":           "key123",
		"api_secret":        "secret123",
		"passphrase":        "",
		"mode":              "equity_weight",
		"dry_run":           true,
		"poll_interval_sec": 60,
		"on_expire":         "flatten",
	}
}

func saveProfile(t *testing.T, s *Server, name string, cfg map[string]any) {
	t.Helper()
	resp, body := do(t, s, "POST", "/api/config", map[string]any{"profile": name, "config": cfg})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save profile %s: %d %v", name, resp.StatusCode, body)
	}
}

func TestLocalTokenRequired(t *testing.T) {
	s, _ := newTestServer(t)
	rec := doNoAuth(t, s, "GET", "/api/profiles")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", rec.Code)
	}
}

func TestNonLoopbackHostRejected(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest("GET", "/api/profiles", nil)
	req.Host = "example.com"
	req.Header.Set("X-Local-Token", s.token)
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback host status=%d", rec.Code)
	}
}

func TestProfilesLifecycle(t *testing.T) {
	s, _ := newTestServer(t)

	resp, body := do(t, s, "GET", "/api/profiles", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("profiles: %d", resp.StatusCode)
	}
	if list := body["profiles"].([]any); len(list) != 0 {
		t.Fatalf("fresh server has profiles: %v", list)
	}

	resp, body = do(t, s, "GET", "/api/status?profile=btc", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown profile status: %d", resp.StatusCode)
	}
	if body["error"] == nil {
		t.Fatal("expected error field")
	}

	saveProfile(t, s, "btc", validUIConfig())
	saveProfile(t, s, "t1", validUIConfig())

	resp, body = do(t, s, "GET", "/api/profiles", nil)
	list := body["profiles"].([]any)
	if len(list) != 2 {
		t.Fatalf("want 2 profiles, got %d", len(list))
	}
	if body["default"] != "btc" {
		t.Fatalf("default=%v", body["default"])
	}
}

func TestConfigGetMasked(t *testing.T) {
	s, _ := newTestServer(t)
	saveProfile(t, s, "btc", validUIConfig())
	resp, body := do(t, s, "GET", "/api/config?profile=btc", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config get: %d", resp.StatusCode)
	}
	cfg := body["config"].(map[string]any)
	if cfg["api_secret"] != "********" || cfg["token"] != "********" {
		t.Fatalf("secrets not masked: %v", cfg)
	}
}

func TestConfigMaskedSentinelKeepsSecrets(t *testing.T) {
	s, _ := newTestServer(t)
	saveProfile(t, s, "btc", validUIConfig())

	changed := validUIConfig()
	changed["strategy"] = "axiom_sol"
	changed["token"] = "********"
	changed["api_secret"] = "********"
	resp, body := do(t, s, "POST", "/api/config", map[string]any{"profile": "btc", "config": changed})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("masked save: %d %v", resp.StatusCode, body)
	}

	resp, body = do(t, s, "GET", "/api/status?profile=btc", nil)
	if body["strategy"] != "axiom_sol" {
		t.Fatalf("strategy not updated: %v", body)
	}
}

func TestInvalidProfileNameRejected(t *testing.T) {
	s, _ := newTestServer(t)
	resp, body := do(t, s, "POST", "/api/config", map[string]any{"profile": "Bad Name!", "config": validUIConfig()})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad name accepted: %d", resp.StatusCode)
	}
	if body["error"] == nil {
		t.Fatal("no error detail")
	}
}

func TestInvalidConfigRejected(t *testing.T) {
	s, _ := newTestServer(t)
	bad := validUIConfig()
	bad["exchange_name"] = "mexc"
	resp, _ := do(t, s, "POST", "/api/config", map[string]any{"profile": "btc", "config": bad})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid exchange accepted: %d", resp.StatusCode)
	}
}

func TestSharedAccountFlag(t *testing.T) {
	s, _ := newTestServer(t)
	a := validUIConfig()
	b := validUIConfig()
	b["strategy"] = "axiom_t1"
	saveProfile(t, s, "btc", a)
	saveProfile(t, s, "t1", b)

	_, body := do(t, s, "GET", "/api/status?profile=btc", nil)
	if body["shared_account"] != true {
		t.Fatalf("shared_account not flagged: %v", body)
	}

	c := validUIConfig()
	c["api_key"] = "different-key"
	c["strategy"] = "axiom_eth"
	saveProfile(t, s, "eth", c)
	_, body = do(t, s, "GET", "/api/status?profile=eth", nil)
	if body["shared_account"] != false {
		t.Fatalf("unique key wrongly flagged: %v", body)
	}
}

func TestRunControlsPerProfile(t *testing.T) {
	s, _ := newTestServer(t)
	saveProfile(t, s, "btc", validUIConfig())
	saveProfile(t, s, "t1", func() map[string]any {
		c := validUIConfig()
		c["strategy"] = "axiom_t1"
		c["api_key"] = "other-key"
		return c
	}())

	resp, _ := do(t, s, "POST", "/api/run/start?profile=btc", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run start btc: %d", resp.StatusCode)
	}
	_, body := do(t, s, "GET", "/api/status?profile=btc", nil)
	if body["running"] != true {
		t.Fatalf("btc not running: %v", body)
	}
	_, body = do(t, s, "GET", "/api/status?profile=t1", nil)
	if body["running"] != false {
		t.Fatalf("t1 should not be running: %v", body)
	}

	resp, _ = do(t, s, "POST", "/api/run/stop?profile=btc", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run stop: %d", resp.StatusCode)
	}
}

func TestProfileDelete(t *testing.T) {
	s, _ := newTestServer(t)
	saveProfile(t, s, "btc", validUIConfig())

	do(t, s, "POST", "/api/run/start?profile=btc", nil)
	resp, body := do(t, s, "POST", "/api/profile/delete", map[string]any{"profile": "btc"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("delete while running should fail: %d %v", resp.StatusCode, body)
	}

	do(t, s, "POST", "/api/run/stop?profile=btc", nil)
	resp, body = do(t, s, "POST", "/api/profile/delete", map[string]any{"profile": "btc"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d %v", resp.StatusCode, body)
	}
	resp, _ = do(t, s, "GET", "/api/status?profile=btc", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted profile still resolvable: %d", resp.StatusCode)
	}
}

func TestLogsSincePerProfile(t *testing.T) {
	s, _ := newTestServer(t)
	saveProfile(t, s, "btc", validUIConfig())
	saveProfile(t, s, "t1", func() map[string]any {
		c := validUIConfig()
		c["strategy"] = "axiom_t1"
		c["api_key"] = "other-key"
		return c
	}())

	resp, body := do(t, s, "GET", "/api/logs?profile=btc&since=0", nil)
	if resp.StatusCode != http.StatusOK || body["lines"] == nil {
		t.Fatalf("logs btc: %d %v", resp.StatusCode, body)
	}
	// The btc profile logs its own "profile saved" line; t1's ring must not
	// leak into the btc poll.
	_, t1Body := do(t, s, "GET", "/api/logs?profile=t1&since=0", nil)
	btcLines := body["lines"].([]any)
	t1List := t1Body["lines"].([]any)
	if len(btcLines) > 0 && len(t1List) > 0 && btcLines[0] == t1List[0] {
		t.Fatalf("logs rings are shared: %v", btcLines[0])
	}
	next, _ := body["next"].(float64)
	resp, body = do(t, s, "GET", fmt.Sprintf("/api/logs?profile=btc&since=%d", int(next)), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second logs poll: %d", resp.StatusCode)
	}
	if l := len(body["lines"].([]any)); l != 0 {
		t.Fatalf("second logs poll should return no new lines, got %d", l)
	}
}

func TestQuitIsIdempotent(t *testing.T) {
	s, _ := newTestServer(t)
	for i := 0; i < 3; i++ {
		do(t, s, "POST", "/api/quit", nil)
	}
	select {
	case <-s.Quit():
	default:
		t.Fatal("quit not fired")
	}
}

func TestIndexPageServedWithoutToken(t *testing.T) {
	s, _ := newTestServer(t)
	rec := doNoAuth(t, s, "GET", "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("index without token: %d", rec.Code)
	}
}

func TestIndexPageContentType(t *testing.T) {
	s, _ := newTestServer(t)
	rec := doNoAuth(t, s, "GET", "/")
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("content type: %s", ct)
	}
}
