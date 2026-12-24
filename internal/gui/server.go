// Package gui serves the embedded web UI on a random loopback port with a
// per-run local token (delivered via the URL fragment) and exposes the local
// control API consumed by the page. It never listens on external interfaces
// and never accepts requests without the token.
package gui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/app"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/config"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/webui"
)

const maskedSecret = "********"

type Server struct {
	mu      sync.Mutex
	cfgPath string
	logs    *app.LogRing
	rt      *app.Runtime
	token   string
	ln      net.Listener
	srv     *http.Server
	quit    chan struct{}
	quitOne sync.Once
}

// New prepares a server bound to a random loopback port. cfgPath is where
// the config file is expected; it may not exist yet (setup mode).
func New(cfgPath string, logs *app.LogRing) (*Server, error) {
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{cfgPath: cfgPath, logs: logs, token: hex.EncodeToString(tok), ln: ln, quit: make(chan struct{})}
	s.loadRuntime()
	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	mux.HandleFunc("GET /api/config", s.auth(s.handleConfigGet))
	mux.HandleFunc("POST /api/config", s.auth(s.handleConfigSet))
	mux.HandleFunc("POST /api/verify", s.auth(s.handleVerify))
	mux.HandleFunc("POST /api/run/start", s.auth(s.handleRunStart))
	mux.HandleFunc("POST /api/run/stop", s.auth(s.handleRunStop))
	mux.HandleFunc("POST /api/run/once", s.auth(s.handleRunOnce))
	mux.HandleFunc("GET /api/status", s.auth(s.handleStatus))
	mux.HandleFunc("POST /api/flatten", s.auth(s.handleFlatten))
	mux.HandleFunc("GET /api/logs", s.auth(s.handleLogs))
	mux.HandleFunc("POST /api/quit", s.auth(s.handleQuit))
	s.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	return s, nil
}

// URL returns the page URL including the fragment token.
func (s *Server) URL() string {
	return fmt.Sprintf("http://%s/#token=%s", s.ln.Addr().String(), s.token)
}

// Quit is closed exactly once when the UI requests process shutdown.
func (s *Server) Quit() <-chan struct{} { return s.quit }

// RequestShutdown triggers the same graceful shutdown from outside the UI
// (e.g. SIGINT).
func (s *Server) RequestShutdown() {
	s.quitOne.Do(func() {
		s.mu.Lock()
		rt := s.rt
		s.mu.Unlock()
		if rt != nil {
			rt.Stop()
			rt.Close()
		}
		close(s.quit)
	})
}

// Start serves until the quit channel fires. When headless is false it also
// opens the page in the system default browser.
func (s *Server) Start(headless bool) error {
	if !headless {
		openBrowser(s.URL())
	}
	errCh := make(chan error, 1)
	go func() { errCh <- s.srv.Serve(s.ln) }()
	select {
	case <-s.quit:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(ctx)
		<-errCh
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *Server) loadRuntime() {
	cfg, err := config.Load(s.cfgPath)
	if err != nil {
		slog.Info("no valid config yet; UI starts in setup mode", "path", s.cfgPath, "err", err)
		return
	}
	rt, err := app.New(s.cfgPath, cfg, s.logs)
	if err != nil {
		slog.Warn("runtime build failed; UI starts in setup mode", "err", err)
		return
	}
	s.rt = rt
}

func (s *Server) runtime() (*app.Runtime, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rt == nil {
		return nil, errors.New("no valid configuration; complete the setup form first")
	}
	return s.rt, nil
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Local-Token") != s.token {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintln(w, `{"error":"local token required"}`)
			return
		}
		if r.TLS != nil || r.Host == "" || !isLoopbackHost(r.Host) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":"local only"}`)
			return
		}
		next(w, r)
	}
}

func isLoopbackHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

func readBody(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return errors.New("empty request body")
	}
	return json.Unmarshal(b, v)
}

type uiConfig struct {
	BaseURL           string  `json:"base_url"`
	Token             string  `json:"token"`
	Strategy          string  `json:"strategy"`
	ExchangeName      string  `json:"exchange_name"`
	APIKey            string  `json:"api_key"`
	APISecret         string  `json:"api_secret"`
	Passphrase        string  `json:"passphrase"`
	Mode              string  `json:"mode"`
	FixedNotionalUSDT float64 `json:"fixed_notional_usdt"`
	FixedQtyBase      float64 `json:"fixed_qty_base"`
	MaxTotalNotional  float64 `json:"max_total_notional_usdt"`
	DryRun            bool    `json:"dry_run"`
	PollIntervalSec   int     `json:"poll_interval_sec"`
	OnExpire          string  `json:"on_expire"`
}

func mask(v string) string {
	if strings.TrimSpace(v) == "" {
		return ""
	}
	return maskedSecret
}

func (s *Server) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rt == nil {
		cfg, err := config.Load(s.cfgPath)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"config": nil})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"config": cfgToUI(cfg)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"config": cfgToUI(s.rt.Config())})
}

func cfgToUI(c *config.Config) uiConfig {
	out := uiConfig{
		BaseURL:           c.Server.BaseURL,
		Token:             mask(c.Server.Token),
		Strategy:          c.Strategy,
		ExchangeName:      c.Exchange.Name,
		APIKey:            mask(c.Exchange.APIKey),
		APISecret:         mask(c.Exchange.APISecret),
		Passphrase:        mask(c.Exchange.Passphrase),
		Mode:              c.Trading.Mode,
		FixedNotionalUSDT: toF(c.Trading.FixedNotionalUSDT),
		FixedQtyBase:      toF(c.Trading.FixedQtyBase),
		MaxTotalNotional:  toF(c.Trading.MaxTotalNotionalUSDT),
		DryRun:            c.Trading.DryRun,
		PollIntervalSec:   c.Trading.PollIntervalSec,
		OnExpire:          c.Trading.OnExpire,
	}
	return out
}

func toF(d decimal.Decimal) float64 { return d.InexactFloat64() }

type setConfigRequest struct {
	Config uiConfig `json:"config"`
}

func (s *Server) handleConfigSet(w http.ResponseWriter, r *http.Request) {
	var req setConfigRequest
	if err := readBody(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	merged := config.Config{
		Server:   config.ServerConfig{BaseURL: req.Config.BaseURL, Token: req.Config.Token},
		Strategy: req.Config.Strategy,
		Exchange: config.ExchangeConfig{
			Name: req.Config.ExchangeName, APIKey: req.Config.APIKey,
			APISecret: req.Config.APISecret, Passphrase: req.Config.Passphrase,
		},
		Trading: config.TradingConfig{
			Mode: req.Config.Mode, OnExpire: req.Config.OnExpire,
			DryRun: req.Config.DryRun, PollIntervalSec: req.Config.PollIntervalSec,
		},
	}
	merged.Trading.FixedNotionalUSDT = fromF(req.Config.FixedNotionalUSDT)
	merged.Trading.FixedQtyBase = fromF(req.Config.FixedQtyBase)
	merged.Trading.MaxTotalNotionalUSDT = fromF(req.Config.MaxTotalNotional)

	if old, err := config.Load(s.cfgPath); err == nil {
		if merged.Server.Token == maskedSecret {
			merged.Server.Token = old.Server.Token
		}
		if merged.Exchange.APIKey == maskedSecret {
			merged.Exchange.APIKey = old.Exchange.APIKey
		}
		if merged.Exchange.APISecret == maskedSecret {
			merged.Exchange.APISecret = old.Exchange.APISecret
		}
		if merged.Exchange.Passphrase == maskedSecret {
			merged.Exchange.Passphrase = old.Exchange.Passphrase
		}
	}
	if err := config.Save(s.cfgPath, &merged); err != nil {
		writeErr(w, err)
		return
	}
	if s.rt != nil {
		s.rt.Stop()
		s.rt.Close()
		s.rt = nil
	}
	rt, err := app.New(s.cfgPath, &merged, s.logs)
	if err != nil {
		writeErr(w, fmt.Errorf("saved, but the runtime could not start: %w", err))
		return
	}
	s.rt = rt
	slog.Info("configuration saved and runtime rebuilt", "strategy", merged.Strategy, "exchange", merged.Exchange.Name, "dry_run", merged.Trading.DryRun)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func fromF(f float64) decimal.Decimal { return decimal.NewFromFloat(f) }

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	res := rt.Verify(ctx)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunStart(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := rt.Start(); err != nil {
		writeErr(w, err)
		return
	}
	slog.Info("trader started", "strategy", rt.Config().Strategy, "dry_run", rt.Config().Trading.DryRun)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRunStop(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		writeErr(w, err)
		return
	}
	rt.Stop()
	slog.Info("trader stopped")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRunOnce(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if err := rt.StepOnce(ctx); err != nil {
		slog.Warn("single step failed", "err", err)
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, rt.Snapshot(ctx))
}

func (s *Server) handleFlatten(w http.ResponseWriter, r *http.Request) {
	rt, err := s.runtime()
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if err := rt.Flatten(ctx); err != nil {
		slog.Error("flatten failed", "err", err)
		writeErr(w, err)
		return
	}
	slog.Warn("emergency flatten executed from UI")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	since, err := strconv.Atoi(r.URL.Query().Get("since"))
	if err != nil || since < 0 {
		since = 0
	}
	lines, next := s.logs.Since(since)
	writeJSON(w, http.StatusOK, map[string]any{"lines": lines, "next": next})
}

func (s *Server) handleQuit(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	rt := s.rt
	s.mu.Unlock()
	if rt != nil {
		rt.Stop()
		rt.Close()
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	s.quitOne.Do(func() { close(s.quit) })
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}
