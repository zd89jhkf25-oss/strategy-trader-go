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
	"sort"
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

type profileRuntime struct {
	name  string
	cfg   *config.Profile
	rt    *app.Runtime
	ring  *app.LogRing
	valid bool
}

type Server struct {
	mu      sync.Mutex
	cfgPath string
	tok     map[string]*profileRuntime
	token   string
	ln      net.Listener
	srv     *http.Server
	quit    chan struct{}
	quitOne sync.Once
}

// New prepares a server bound to a random loopback port. cfgPath is where
// the config file is expected; it may not exist yet (setup mode). Invalid
// profiles are loaded as editable-but-not-runnable entries.
func New(cfgPath string) (*Server, error) {
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{cfgPath: cfgPath, tok: map[string]*profileRuntime{}, token: hex.EncodeToString(tok), ln: ln, quit: make(chan struct{})}
	s.loadProfiles()
	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	mux.HandleFunc("GET /api/profiles", s.auth(s.handleProfiles))
	mux.HandleFunc("GET /api/config", s.auth(s.handleConfigGet))
	mux.HandleFunc("POST /api/config", s.auth(s.handleConfigSet))
	mux.HandleFunc("POST /api/profile/delete", s.auth(s.handleProfileDelete))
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

// RedactedURL returns the page URL with the token masked, safe for logs. The
// token is delivered only via the URL fragment and the headless stdout print.
func (s *Server) RedactedURL() string {
	return fmt.Sprintf("http://%s/#token=%s", s.ln.Addr().String(), maskedSecret)
}

// Quit is closed exactly once when the UI requests process shutdown.
func (s *Server) Quit() <-chan struct{} { return s.quit }

// RequestShutdown triggers the same graceful shutdown from outside the UI
// (e.g. SIGINT).
func (s *Server) RequestShutdown() {
	s.quitOne.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, p := range s.tok {
			if p.rt != nil {
				p.rt.Stop()
				p.rt.Close()
			}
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

func (s *Server) loadProfiles() {
	cfg, err := config.Load(s.cfgPath)
	if err != nil {
		if !errors.Is(err, config.ErrNotExist) {
			slog.Warn("config load failed; UI starts in setup mode", "err", err)
		}
		return
	}
	for _, name := range cfg.Names() {
		p := cfg.Profiles[name]
		pr := &profileRuntime{name: name, cfg: p, ring: app.NewLogRing(500), valid: true}
		rt, err := app.New(s.cfgPath, name, p, pr.ring)
		if err != nil {
			slog.Warn("profile runtime build failed; editable only", "profile", name, "err", err)
			pr.valid = false
		} else {
			pr.rt = rt
		}
		s.tok[name] = pr
	}
	slog.Info("profiles loaded", "count", len(s.tok), "default", cfg.Default())
}

func (s *Server) profile(r *http.Request) (*profileRuntime, error) {
	name := strings.TrimSpace(r.URL.Query().Get("profile"))
	if name == "" {
		return nil, errors.New("profile parameter required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.tok[name]
	if !ok {
		return nil, fmt.Errorf("unknown profile %q", name)
	}
	return p, nil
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

func writeNotFound(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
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

func toF(d decimal.Decimal) float64 { return d.InexactFloat64() }

func fromF(f float64) decimal.Decimal { return decimal.NewFromFloat(f) }

type profileSummary struct {
	Name          string `json:"name"`
	Strategy      string `json:"strategy"`
	Exchange      string `json:"exchange"`
	DryRun        bool   `json:"dry_run"`
	Running       bool   `json:"running"`
	Status        string `json:"status"`
	Valid         bool   `json:"valid"`
	SharedAccount bool   `json:"shared_account"`
}

func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, _ := config.Load(s.cfgPath)
	names := make([]string, 0, len(s.tok))
	for n := range s.tok {
		names = append(names, n)
	}
	sort.Strings(names)
	shared := s.sharedAccountNoLock(names)
	out := make([]profileSummary, 0, len(names))
	for _, n := range names {
		p := s.tok[n]
		sum := profileSummary{Name: n, Strategy: p.cfg.Strategy, Exchange: p.cfg.Exchange.Name, DryRun: p.cfg.Trading.DryRun, Valid: p.valid, SharedAccount: shared[n]}
		if p.rt != nil {
			sum.Running = p.rt.Running()
			sum.Status = p.rt.StatusText()
		}
		out = append(out, sum)
	}
	def := ""
	if cfg != nil {
		def = cfg.Default()
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": out, "default": def})
}

func (s *Server) sharedAccountNoLock(names []string) map[string]bool {
	seen := map[string][]string{}
	for _, n := range names {
		p := s.tok[n]
		if p == nil || p.cfg == nil {
			continue
		}
		key := p.cfg.Exchange.Name + "|" + p.cfg.Exchange.APIKey
		seen[key] = append(seen[key], n)
	}
	out := map[string]bool{}
	for _, group := range seen {
		if len(group) > 1 {
			for _, n := range group {
				out[n] = true
			}
		}
	}
	return out
}

func cfgToUI(c *config.Profile) uiConfig {
	return uiConfig{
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
}

func (s *Server) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	p, err := s.profile(r)
	if err != nil {
		writeNotFound(w, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"config": cfgToUI(p.cfg)})
}

type setConfigRequest struct {
	Profile string   `json:"profile"`
	Config  uiConfig `json:"config"`
}

func profileFromUI(in uiConfig) config.Profile {
	return config.Profile{
		Server:   config.ServerConfig{BaseURL: in.BaseURL, Token: in.Token},
		Strategy: in.Strategy,
		Exchange: config.ExchangeConfig{
			Name:       in.ExchangeName,
			APIKey:     in.APIKey,
			APISecret:  in.APISecret,
			Passphrase: in.Passphrase,
		},
		Trading: config.TradingConfig{
			Mode:                 in.Mode,
			FixedNotionalUSDT:    fromF(in.FixedNotionalUSDT),
			FixedQtyBase:         fromF(in.FixedQtyBase),
			MaxTotalNotionalUSDT: fromF(in.MaxTotalNotional),
			DryRun:               in.DryRun,
			PollIntervalSec:      in.PollIntervalSec,
			OnExpire:             in.OnExpire,
		},
	}
}

func (s *Server) handleConfigSet(w http.ResponseWriter, r *http.Request) {
	var req setConfigRequest
	if err := readBody(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	name := strings.TrimSpace(req.Profile)
	if !config.ValidProfileName(name) {
		writeErr(w, errors.New("profile name must be lowercase letters, digits, - or _ (1-32 chars)"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	merged := profileFromUI(req.Config)
	if old := s.tok[name]; old != nil && old.cfg != nil {
		if merged.Server.Token == maskedSecret {
			merged.Server.Token = old.cfg.Server.Token
		}
		if merged.Exchange.APIKey == maskedSecret {
			merged.Exchange.APIKey = old.cfg.Exchange.APIKey
		}
		if merged.Exchange.APISecret == maskedSecret {
			merged.Exchange.APISecret = old.cfg.Exchange.APISecret
		}
		if merged.Exchange.Passphrase == maskedSecret {
			merged.Exchange.Passphrase = old.cfg.Exchange.Passphrase
		}
	}
	if err := merged.Validate(); err != nil {
		writeErr(w, fmt.Errorf("profile %q: %w", name, err))
		return
	}

	cfg, err := config.Load(s.cfgPath)
	if err != nil {
		if !errors.Is(err, config.ErrNotExist) {
			writeErr(w, err)
			return
		}
		cfg = &config.Config{Profiles: map[string]*config.Profile{}}
	}
	cfg.Profiles[name] = &merged
	if cfg.DefaultProfile == "" {
		cfg.DefaultProfile = name
	}
	if err := config.Save(s.cfgPath, cfg); err != nil {
		writeErr(w, err)
		return
	}
	if p := s.tok[name]; p != nil {
		if p.rt != nil {
			p.rt.Stop()
			p.rt.Close()
		}
		delete(s.tok, name)
	}
	ring := app.NewLogRing(500)
	pr := &profileRuntime{name: name, cfg: &merged, ring: ring, valid: true}
	rt, err := app.New(s.cfgPath, name, &merged, ring)
	if err != nil {
		pr.valid = false
		s.tok[name] = pr
		writeErr(w, fmt.Errorf("saved, but the runtime could not start: %w", err))
		return
	}
	pr.rt = rt
	s.tok[name] = pr
	slog.Info("profile saved", "profile", name, "strategy", merged.Strategy, "exchange", merged.Exchange.Name, "dry_run", merged.Trading.DryRun)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type deleteProfileRequest struct {
	Profile string `json:"profile"`
}

func (s *Server) handleProfileDelete(w http.ResponseWriter, r *http.Request) {
	var req deleteProfileRequest
	if err := readBody(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	name := strings.TrimSpace(req.Profile)
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.tok[name]
	if !ok {
		writeNotFound(w, fmt.Errorf("unknown profile %q", name))
		return
	}
	if p.rt != nil && p.rt.Running() {
		writeErr(w, errors.New("stop the trader before deleting this profile"))
		return
	}
	cfg, err := config.Load(s.cfgPath)
	if err == nil {
		delete(cfg.Profiles, name)
		if cfg.DefaultProfile == name {
			cfg.DefaultProfile = cfg.Default()
		}
		if err := config.Save(s.cfgPath, cfg); err != nil {
			writeErr(w, err)
			return
		}
	}
	if p.rt != nil {
		p.rt.Close()
	}
	delete(s.tok, name)
	slog.Info("profile deleted", "profile", name, "state_dir_kept", true)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) runnable(w http.ResponseWriter, r *http.Request) (*profileRuntime, error) {
	p, err := s.profile(r)
	if err != nil {
		writeNotFound(w, err)
		return nil, err
	}
	if p.rt == nil {
		writeErr(w, errors.New("this profile is not runnable; fix its configuration first"))
		return nil, errors.New("not runnable")
	}
	return p, nil
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	p, err := s.runnable(w, r)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	res := p.rt.Verify(ctx)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunStart(w http.ResponseWriter, r *http.Request) {
	p, err := s.runnable(w, r)
	if err != nil {
		return
	}
	if err := p.rt.Start(); err != nil {
		writeErr(w, err)
		return
	}
	slog.Info("trader started", "profile", p.name, "strategy", p.rt.Config().Strategy, "dry_run", p.rt.Config().Trading.DryRun)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRunStop(w http.ResponseWriter, r *http.Request) {
	p, err := s.runnable(w, r)
	if err != nil {
		return
	}
	p.rt.Stop()
	slog.Info("trader stopped", "profile", p.name)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRunOnce(w http.ResponseWriter, r *http.Request) {
	p, err := s.runnable(w, r)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if err := p.rt.StepOnce(ctx); err != nil {
		slog.Warn("single step failed", "profile", p.name, "err", err)
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	p, err := s.profile(r)
	if err != nil {
		writeNotFound(w, err)
		return
	}
	if p.rt == nil {
		writeErr(w, errors.New("this profile is not runnable; fix its configuration first"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	snap := p.rt.Snapshot(ctx)
	s.mu.Lock()
	names := make([]string, 0, len(s.tok))
	for n := range s.tok {
		names = append(names, n)
	}
	shared := s.sharedAccountNoLock(names)[p.name]
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, statusEnvelope{Snapshot: snap, Profile: p.name, SharedAccount: shared})
}

func (s *Server) handleFlatten(w http.ResponseWriter, r *http.Request) {
	p, err := s.runnable(w, r)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if err := p.rt.Flatten(ctx); err != nil {
		slog.Error("flatten failed", "profile", p.name, "err", err)
		writeErr(w, err)
		return
	}
	slog.Warn("emergency flatten executed from UI", "profile", p.name)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	p, err := s.profile(r)
	if err != nil {
		writeNotFound(w, err)
		return
	}
	since, perr := strconv.Atoi(r.URL.Query().Get("since"))
	if perr != nil || since < 0 {
		since = 0
	}
	lines, next := p.ring.Since(since)
	writeJSON(w, http.StatusOK, map[string]any{"lines": lines, "next": next})
}

func (s *Server) handleQuit(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	for _, p := range s.tok {
		if p.rt != nil {
			p.rt.Stop()
			p.rt.Close()
		}
	}
	s.mu.Unlock()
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

type statusEnvelope struct {
	app.Snapshot
	Profile       string `json:"profile"`
	SharedAccount bool   `json:"shared_account"`
}
