package gui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/app"
)

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	s, err := New(cfgPath, app.NewLogRing(100))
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

func TestLocalTokenRequired(t *testing.T) {
	s, _ := newTestServer(t)
	rec := doNoAuth(t, s, "GET", "/api/status")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", rec.Code)
	}
}

func TestNonLoopbackHostRejected(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest("GET", "/api/status", nil)
	req.Host = "example.com"
	req.Header.Set("X-Local-Token", s.token)
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback host status=%d", rec.Code)
	}
}

func TestIndexPageServedWithoutToken(t *testing.T) {
	s, _ := newTestServer(t)
	rec := doNoAuth(t, s, "GET", "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("index without token: %d", rec.Code)
	}
}

func TestStatusBeforeConfig(t *testing.T) {
	s, _ := newTestServer(t)
	resp, body := do(t, s, "GET", "/api/status", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status before config: %d", resp.StatusCode)
	}
	if body["error"] == nil {
		t.Fatalf("expected error field, got %v", body)
	}
}

func TestConfigLifecycleSmoke(t *testing.T) {
	s, _ := newTestServer(t)

	resp, _ := do(t, s, "GET", "/api/config", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config get before save: %d", resp.StatusCode)
	}

	resp, body := do(t, s, "POST", "/api/config", map[string]any{"config": validUIConfig()})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config save: %d %v", resp.StatusCode, body)
	}

	resp, body = do(t, s, "GET", "/api/config", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config get: %d", resp.StatusCode)
	}
	cfg := body["config"].(map[string]any)
	if cfg["api_secret"] != "********" || cfg["token"] != "********" {
		t.Fatalf("secrets not masked: %v", cfg)
	}

	resp, body = do(t, s, "GET", "/api/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d %v", resp.StatusCode, body)
	}
	if body["strategy"] != "axiom_btc" || body["dry_run"] != true {
		t.Fatalf("status body: %v", body)
	}

	resp, _ = do(t, s, "POST", "/api/run/start", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run start: %d", resp.StatusCode)
	}
	resp, body = do(t, s, "GET", "/api/status", nil)
	if body["running"] != true {
		t.Fatalf("not running after start: %v", body)
	}

	resp, _ = do(t, s, "POST", "/api/run/stop", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run stop: %d", resp.StatusCode)
	}

	resp, body = do(t, s, "GET", "/api/logs?since=0", nil)
	if resp.StatusCode != http.StatusOK || body["lines"] == nil {
		t.Fatalf("logs: %d %v", resp.StatusCode, body)
	}
	next, _ := body["next"].(float64)
	resp, body = do(t, s, "GET", fmt.Sprintf("/api/logs?since=%d", int(next)), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second logs poll: %d", resp.StatusCode)
	}
	if l := len(body["lines"].([]any)); l != 0 {
		t.Fatalf("second logs poll should return no new lines, got %d", l)
	}

	resp, body = do(t, s, "POST", "/api/quit", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("quit: %d", resp.StatusCode)
	}
	select {
	case <-s.Quit():
	case <-time.After(2 * time.Second):
		t.Fatal("quit channel not closed")
	}
}

func TestConfigSaveMaskedSentinelKeepsSecrets(t *testing.T) {
	s, _ := newTestServer(t)
	resp, body := do(t, s, "POST", "/api/config", map[string]any{"config": validUIConfig()})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial save: %d %v", resp.StatusCode, body)
	}

	changed := validUIConfig()
	changed["strategy"] = "axiom_sol"
	changed["token"] = "********"
	changed["api_secret"] = "********"
	resp, body = do(t, s, "POST", "/api/config", map[string]any{"config": changed})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("masked save: %d %v", resp.StatusCode, body)
	}

	resp, body = do(t, s, "GET", "/api/status", nil)
	if body["strategy"] != "axiom_sol" {
		t.Fatalf("strategy not updated: %v", body)
	}
}

func TestInvalidConfigRejected(t *testing.T) {
	s, _ := newTestServer(t)
	bad := validUIConfig()
	bad["exchange_name"] = "mexc"
	resp, body := do(t, s, "POST", "/api/config", map[string]any{"config": bad})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid exchange accepted: %d", resp.StatusCode)
	}
	if body["error"] == nil {
		t.Fatal("no error detail")
	}
}

func TestIndexPageContentType(t *testing.T) {
	s, _ := newTestServer(t)
	rec := doNoAuth(t, s, "GET", "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("index: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("content type: %s", ct)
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
