// Package app wires config, the strategy API client, one exchange adapter,
// the local state store and the execution engine into a controllable runtime
// shared by the GUI and the CLI.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/api"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/config"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/engine"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/exchange"
	statestore "github.com/zd89jhkf25-oss/strategy-trader-go/internal/state"
)

type Runtime struct {
	mu      sync.Mutex
	cfgPath string
	profile string
	cfg     *config.Profile
	api     *api.Client
	ex      exchange.Exchange
	st      *statestore.Store
	eng     *engine.Engine
	cancel  context.CancelFunc
	running bool
	lastErr string

	stateDir string
	logs     *LogRing

	lockPath  string
	lockHeld  bool
	touchStop chan struct{}
}

// lockStaleAfter bounds how long a crashed process's lockfile can block a
// profile. Live holders refresh the mtime every 30s while running.
var lockStaleAfter = 10 * time.Minute

func (r *Runtime) lockFile() string {
	if r.lockPath == "" {
		r.lockPath = filepath.Join(r.stateDir, "trader.lock")
	}
	return r.lockPath
}

// acquireLock takes an exclusive O_EXCL lockfile in the profile state dir so
// two processes cannot drive the same profile's state and order journal. A
// lock older than lockStaleAfter is treated as a crashed holder and removed.
func (r *Runtime) acquireLock() error {
	if r.lockHeld {
		return nil
	}
	path := r.lockFile()
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			r.lockHeld = true
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		info, ierr := os.Stat(path)
		if ierr != nil {
			return ierr
		}
		if time.Since(info.ModTime()) > lockStaleAfter {
			_ = os.Remove(path)
			continue
		}
		return fmt.Errorf("profile %q is already running in another process; if that is wrong, remove %s after confirming no trader is active", r.profile, path)
	}
	return fmt.Errorf("could not acquire lock %s", path)
}

func (r *Runtime) releaseLock() {
	if !r.lockHeld {
		return
	}
	if r.touchStop != nil {
		close(r.touchStop)
		r.touchStop = nil
	}
	_ = os.Remove(r.lockFile())
	r.lockHeld = false
}

// touchLock keeps the lockfile mtime fresh while the engine loop runs so a
// healthy long-running process is never treated as crashed.
func (r *Runtime) touchLock() {
	r.touchStop = make(chan struct{})
	path := r.lockFile()
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-r.touchStop:
				return
			case <-t.C:
				now := time.Now()
				_ = os.Chtimes(path, now, now)
			}
		}
	}()
}

// New builds one profile's runtime. State lives in
// <config dir>/data/<profile>.
func New(cfgPath, profileName string, cfg *config.Profile, logs *LogRing) (*Runtime, error) {
	if cfg == nil {
		return nil, errors.New("nil profile")
	}
	if !config.ValidProfileName(profileName) {
		return nil, fmt.Errorf("invalid profile name %q", profileName)
	}
	if logs == nil {
		logs = NewLogRing(500)
	}
	cl, err := api.New(cfg.Server.BaseURL, cfg.Server.Token, nil)
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	ex, err := exchange.New(exchange.Config{
		Name: cfg.Exchange.Name, APIKey: cfg.Exchange.APIKey,
		APISecret: cfg.Exchange.APISecret, Passphrase: cfg.Exchange.Passphrase,
		BaseURL: cfg.Exchange.BaseURL,
	})
	if err != nil {
		return nil, fmt.Errorf("exchange: %w", err)
	}
	dir := filepath.Dir(cfgPath)
	stateDir := filepath.Join(dir, "data", profileName)
	st, err := statestore.Open(stateDir)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	eng, err := engine.New(engine.Config{
		StrategyID:            cfg.Strategy,
		ExchangeName:          cfg.Exchange.Name,
		DryRun:                cfg.Trading.DryRun,
		MaxLeverage:           cfg.Trading.MaxLeverage,
		MaxTotalNotionalUSDT:  cfg.Trading.MaxTotalNotionalUSDT,
		PerSymbolNotionalUSDT: cfg.PerSymbolNotionalUSDT(),
		FixedQtyBase:          cfg.Trading.FixedQtyBase,
		PollInterval:          time.Duration(cfg.Trading.PollIntervalSec) * time.Second,
		OnExpire:              cfg.Trading.OnExpire,
	}, st, ex, cl)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("engine: %w", err)
	}
	eng.Log = NewProfileLogger(logs)
	return &Runtime{
		cfgPath: cfgPath, profile: profileName, cfg: cfg, api: cl, ex: ex, st: st, eng: eng,
		stateDir: stateDir, logs: logs,
	}, nil
}

// Rebuild replaces the runtime pieces from a new profile definition.
// It refuses while running.
func (r *Runtime) Rebuild(cfg *config.Profile) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return errors.New("stop the trader before changing the configuration")
	}
	cl, err := api.New(cfg.Server.BaseURL, cfg.Server.Token, nil)
	if err != nil {
		return err
	}
	ex, err := exchange.New(exchange.Config{
		Name: cfg.Exchange.Name, APIKey: cfg.Exchange.APIKey,
		APISecret: cfg.Exchange.APISecret, Passphrase: cfg.Exchange.Passphrase,
		BaseURL: cfg.Exchange.BaseURL,
	})
	if err != nil {
		return err
	}
	st, err := statestore.Open(r.stateDir)
	if err != nil {
		return err
	}
	eng, err := engine.New(engine.Config{
		StrategyID:            cfg.Strategy,
		ExchangeName:          cfg.Exchange.Name,
		DryRun:                cfg.Trading.DryRun,
		MaxLeverage:           cfg.Trading.MaxLeverage,
		MaxTotalNotionalUSDT:  cfg.Trading.MaxTotalNotionalUSDT,
		PerSymbolNotionalUSDT: cfg.PerSymbolNotionalUSDT(),
		FixedQtyBase:          cfg.Trading.FixedQtyBase,
		PollInterval:          time.Duration(cfg.Trading.PollIntervalSec) * time.Second,
		OnExpire:              cfg.Trading.OnExpire,
	}, st, ex, cl)
	if err != nil {
		st.Close()
		return err
	}
	r.st.Close()
	r.cfg, r.api, r.ex, r.st, r.eng = cfg, cl, ex, st, eng
	return nil
}

func (r *Runtime) Config() *config.Profile {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg
}

func (r *Runtime) Profile() string { return r.profile }

func (r *Runtime) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *Runtime) LastError() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastErr
}

// Start launches the engine polling loop in the background. It acquires the
// profile lock and calibrates the exchange clock (Binance) first.
func (r *Runtime) Start() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return errors.New("already running")
	}
	if err := r.acquireLock(); err != nil {
		return err
	}
	r.syncTimeLocked()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.running = true
	r.lastErr = ""
	r.touchLock()
	go r.eng.Run(ctx)
	return nil
}

// syncTimeLocked best-effort calibrates Binance signed-request timestamps;
// exchanges without a SyncTime implementation are skipped.
func (r *Runtime) syncTimeLocked() {
	if fs, ok := r.ex.(exchange.FundingExchange); ok {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := fs.SyncTime(cctx); err != nil {
			slog.Warn("exchange clock sync failed; signed requests rely on the local clock", "err", err)
		}
	}
}

// Stop cancels the polling loop and releases the profile lock.
func (r *Runtime) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	r.running = false
	r.releaseLock()
}

// StepOnce runs one poll-and-execute cycle under the profile lock.
func (r *Runtime) StepOnce(ctx context.Context) error {
	r.mu.Lock()
	if err := r.acquireLock(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()
	defer r.releaseLock()
	err := r.eng.Step(ctx)
	r.setStepErr(err)
	return err
}

func (r *Runtime) setStepErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.lastErr = err.Error()
	} else {
		r.lastErr = ""
	}
}

// Flatten is the emergency reduce-only flatten. It takes the profile lock so
// a manual flatten cannot race another process driving the same profile.
func (r *Runtime) Flatten(ctx context.Context) error {
	r.mu.Lock()
	if err := r.acquireLock(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()
	defer r.releaseLock()
	return r.eng.Flatten(ctx)
}

// Snapshot aggregates engine state, equity and runtime flags for the UI.
type Snapshot struct {
	Running      bool                `json:"running"`
	DryRun       bool                `json:"dry_run"`
	Exchange     string              `json:"exchange"`
	Strategy     string              `json:"strategy"`
	Status       string              `json:"status"`
	AppliedSeq   int64               `json:"applied_seq"`
	BarCloseTime *time.Time          `json:"bar_close_time,omitempty"`
	ExpiresAt    *time.Time          `json:"expires_at,omitempty"`
	GraceUntil   *time.Time          `json:"grace_until,omitempty"`
	Targets      []engineTarget      `json:"targets"`
	Positions    map[string]position `json:"positions"`
	RecentOrders []orderIntent       `json:"recent_orders"`
	Equity       *string             `json:"equity,omitempty"`
	LastError    string              `json:"last_error,omitempty"`
}

type engineTarget struct {
	Symbol    string  `json:"symbol"`
	TargetPos int     `json:"target_pos"`
	Weight    float64 `json:"weight"`
}

type position struct {
	Symbol  string `json:"symbol"`
	Side    int    `json:"side"`
	Qty     string `json:"qty"`
	EntryPx string `json:"entry_px"`
}

type orderIntent struct {
	ClientOrderID string `json:"client_order_id"`
	Symbol        string `json:"symbol"`
	Side          string `json:"side"`
	Qty           string `json:"qty"`
	ReduceOnly    bool   `json:"reduce_only"`
	Reason        string `json:"reason"`
	Status        string `json:"status"`
	AvgPrice      string `json:"avg_price,omitempty"`
	CreatedAt     string `json:"created_at"`
}

func (r *Runtime) Snapshot(ctx context.Context) Snapshot {
	r.mu.Lock()
	cfg := r.cfg
	running, lastErr := r.running, r.lastErr
	eng := r.eng
	ex := r.ex
	r.mu.Unlock()

	snap, _ := eng.Snapshot(ctx)
	out := Snapshot{
		Running: running, DryRun: cfg.Trading.DryRun,
		Exchange: cfg.Exchange.Name, Strategy: cfg.Strategy,
		Status: snap.Status, AppliedSeq: snap.AppliedSeq,
		LastError: lastErr,
	}
	if !snap.BarCloseTime.IsZero() {
		out.BarCloseTime = &snap.BarCloseTime
	}
	if snap.ExpiresAt != nil {
		out.ExpiresAt = snap.ExpiresAt
	}
	if snap.GraceUntil != nil {
		out.GraceUntil = snap.GraceUntil
	}
	for _, t := range snap.Targets {
		out.Targets = append(out.Targets, engineTarget{Symbol: t.Symbol, TargetPos: t.TargetPos, Weight: t.Weight})
	}
	out.Positions = map[string]position{}
	for sym, p := range snap.Positions {
		out.Positions[sym] = position{Symbol: sym, Side: p.Side, Qty: p.Qty, EntryPx: p.EntryPx}
	}
	for _, i := range snap.RecentIntents {
		out.RecentOrders = append(out.RecentOrders, orderIntent{
			ClientOrderID: i.ClientOrderID, Symbol: i.Symbol, Side: i.Side, Qty: i.Qty,
			ReduceOnly: i.ReduceOnly, Reason: i.Reason, Status: i.Status, AvgPrice: i.AvgPrice,
			CreatedAt: i.CreatedAt.Format(time.RFC3339),
		})
	}
	if !cfg.Trading.DryRun {
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		if eq, err := ex.Balance(ctx); err == nil {
			v := eq.StringFixed(2)
			out.Equity = &v
		}
		cancel()
	}
	return out
}

// Logs returns the tail of the in-process log ring.
func (r *Runtime) Logs() []string { return r.logs.Tail() }

func (r *Runtime) Close() {
	r.Stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st != nil {
		r.st.Close()
	}
}

// VerifyStep is one connectivity self-check result.
type VerifyStep struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// VerifyResult is the combined self-check outcome.
type VerifyResult struct {
	OK    bool         `json:"ok"`
	Steps []VerifyStep `json:"steps"`
}

// Verify checks the service token, the subscription binding and the
// exchange credentials with read-only calls.
func (r *Runtime) Verify(ctx context.Context) VerifyResult {
	res := VerifyResult{OK: true}
	r.mu.Lock()
	cl, ex, cfg := r.api, r.ex, r.cfg
	r.mu.Unlock()

	step := func(name string, fn func() (string, error)) VerifyStep {
		detail, err := fn()
		s := VerifyStep{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			s.Detail = err.Error()
			res.OK = false
		}
		res.Steps = append(res.Steps, s)
		return s
	}

	step("api_token", func() (string, error) {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		me, err := cl.Me(cctx)
		if err != nil {
			return "", err
		}
		sub := me.Subscription
		if me.StrategyID != cfg.Strategy {
			return "", fmt.Errorf("token is bound to strategy %q, config says %q", me.StrategyID, cfg.Strategy)
		}
		detail := fmt.Sprintf("subscription %s", sub.Status)
		if sub.ExpiresAt != nil {
			detail += " until " + sub.ExpiresAt.Format("2006-01-02")
		}
		if !sub.Active {
			return detail, fmt.Errorf("subscription is not active (%s)", sub.Status)
		}
		return detail, nil
	})

	step("strategy_state", func() (string, error) {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		st, err := cl.State(cctx, cfg.Strategy)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("seq=%d bar=%s symbols=%d", st.Seq, st.BarCloseTime.Format("2006-01-02 15:04"), len(st.Symbols)), nil
	})

	step("exchange", func() (string, error) {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		eq, err := ex.Balance(cctx)
		if err != nil {
			return "", err
		}
		return "equity " + eq.StringFixed(2) + " USDT", nil
	})

	return res
}

// MkdirState ensures the data directory exists (call after New).
func (r *Runtime) StateDir() string { return r.stateDir }

// StatusText exposes the engine status string for UI summaries.
func (r *Runtime) StatusText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.eng == nil {
		return ""
	}
	return r.eng.Status()
}
