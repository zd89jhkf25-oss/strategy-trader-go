// Package engine executes strategy target positions on a dedicated exchange
// sub-account with deterministic idempotent orders, reconciliation, and the
// expiry grace -> reduceOnly flatten lifecycle.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/api"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/exchange"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
	statestore "github.com/zd89jhkf25-oss/strategy-trader-go/internal/state"
)

type DataAPI interface {
	State(ctx context.Context, strategyID string) (proto.StateResponse, error)
}

type Config struct {
	StrategyID            string
	ExchangeName          string
	DryRun                bool
	MaxLeverage           int
	MaxTotalNotionalUSDT  decimal.Decimal
	PerSymbolNotionalUSDT decimal.Decimal
	// FixedQtyBase is the per-unit base quantity for etf-targets.v1
	// fixed_unit sizing (qty = |target_weight| × FixedQtyBase).
	FixedQtyBase       decimal.Decimal
	PollInterval       time.Duration
	GraceHours         int
	OnExpire           string // flatten (default) | hold
	ExpectedVersion    string
	ExpectedParamsHash string
}

func (c *Config) normalize() {
	if c.MaxLeverage == 0 {
		c.MaxLeverage = 1
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 60 * time.Second
	}
	if c.GraceHours <= 0 {
		c.GraceHours = 24
	}
	c.OnExpire = strings.ToLower(strings.TrimSpace(c.OnExpire))
	if c.OnExpire == "" {
		c.OnExpire = "flatten"
	}
}

const (
	StateActive       = "ACTIVE"
	StateExpiredGrace = "EXPIRED_GRACE"
	StateFlattening   = "FLATTENING"
	StateFlattened    = "FLATTENED"
	StateHoldExpired  = "HOLD_EXPIRED"
	StateHalted       = "HALTED"
	StateStale        = "STALE"
)

type Engine struct {
	cfg Config
	st  *statestore.Store
	ex  exchange.Exchange
	api DataAPI
	Now func() time.Time
	// Log receives this engine's runtime warnings; defaults to slog.Default().
	Log *slog.Logger

	initialized  bool
	leverageSet  map[string]bool
	status       string
	expiresAt    *time.Time
	lastBarClose time.Time
	lastSuccess  time.Time
	consecutive  int
	halted       bool
}

func New(cfg Config, st *statestore.Store, ex exchange.Exchange, api DataAPI) (*Engine, error) {
	cfg.normalize()
	if cfg.StrategyID == "" {
		return nil, errors.New("engine: strategy id required")
	}
	if cfg.MaxLeverage < 1 || cfg.MaxLeverage > 20 {
		return nil, errors.New("engine: max_leverage must be in 1..20")
	}
	if cfg.OnExpire != "flatten" && cfg.OnExpire != "hold" {
		return nil, errors.New("engine: on_expire must be flatten or hold")
	}
	if api == nil {
		return nil, errors.New("engine: data api required")
	}
	if st == nil {
		return nil, errors.New("engine: state store required")
	}
	if ex == nil {
		return nil, errors.New("engine: exchange required")
	}
	return &Engine{
		cfg: cfg, st: st, ex: ex, api: api,
		Now:         func() time.Time { return time.Now().UTC().Truncate(time.Second) },
		Log:         slog.Default(),
		leverageSet: make(map[string]bool),
		status:      StateActive,
	}, nil
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC().Truncate(time.Second)
}

func (e *Engine) graceDuration() time.Duration {
	return time.Duration(e.cfg.GraceHours) * time.Hour
}

func (e *Engine) Status() string { return e.status }

// Run executes Step on a fixed poll interval until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) {
	t := time.NewTicker(e.cfg.PollInterval)
	defer t.Stop()
	for {
		if err := e.Step(ctx); err != nil {
			e.Log.Error("engine step failed", "strategy", e.cfg.StrategyID, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Step fetches one verified state snapshot and drives execution/expiry.
func (e *Engine) Step(ctx context.Context) error {
	now := e.now()
	applied, hasApplied, err := e.st.GetAppliedState(e.cfg.StrategyID)
	if err != nil {
		return err
	}
	if hasApplied {
		e.expiresAt = applied.ExpiresAt
		e.lastBarClose = applied.BarCloseTime
	}
	if e.expiresAt == nil {
		if exp, err := e.st.GetExpiresAt(e.cfg.StrategyID); err == nil {
			e.expiresAt = exp
		}
	}

	if !e.initialized {
		if !e.cfg.DryRun && e.ex != nil {
			if err := e.ex.EnsureOneWay(ctx); err != nil {
				return fmt.Errorf("exchange account mode check: %w", err)
			}
		}
		e.initialized = true
	}

	state, stateErr := e.api.State(ctx, e.cfg.StrategyID)
	if stateErr == nil {
		if err := e.validateState(state, hasApplied, applied); err != nil {
			_ = e.st.LogSignal(e.cfg.StrategyID, state.Seq, state.BarCloseTime, now, false, "")
			return err
		}
		if state.Policy != nil {
			// The server policy is authoritative: per-strategy leverage
			// (ETF strategies run 5x) is adopted, out-of-range values are
			// rejected rather than silently clamped.
			if state.Policy.MaxLeverage != 0 {
				if state.Policy.MaxLeverage < 1 || state.Policy.MaxLeverage > 20 {
					return errors.New("server policy requires unsupported leverage")
				}
				e.cfg.MaxLeverage = state.Policy.MaxLeverage
			}
			if state.Policy.GraceHours > 0 {
				e.cfg.GraceHours = state.Policy.GraceHours
			}
			if state.Policy.OnExpire == "flatten" || state.Policy.OnExpire == "hold" {
				e.cfg.OnExpire = state.Policy.OnExpire
			}
		}
		e.expiresAt = state.ExpiresAt
		e.lastBarClose = state.BarCloseTime
		_ = e.st.SetExpiresAt(e.cfg.StrategyID, state.ExpiresAt)
		_ = e.st.LogSignal(e.cfg.StrategyID, state.Seq, state.BarCloseTime, now, true, stateHash(state))
		if state.ExpiresAt != nil && !now.Before(*state.ExpiresAt) {
			return e.handleExpired(ctx, now)
		}
		// Version pinning: entries stay blocked on an unexplained strategy
		// version change, but the expiry path above still runs so an expired
		// subscription always flattens regardless.
		if state.StrategyVersion != "" {
			stored, gerr := e.st.GetStrategyVersion(e.cfg.StrategyID)
			if gerr == nil {
				if stored == "" {
					_ = e.st.SetStrategyVersion(e.cfg.StrategyID, state.StrategyVersion)
				} else if stored != state.StrategyVersion {
					e.status = StateStale
					return fmt.Errorf("strategy version changed %s -> %s; new entries blocked until you review the change and reset this profile's state", stored, state.StrategyVersion)
				}
			}
		}
		if now.After(state.BarCloseTime.Add(2 * time.Duration(state.IntervalMin) * time.Minute)) {
			e.status = StateStale
			e.Log.Warn("strategy state is stale; blocking new entries", "strategy", e.cfg.StrategyID, "bar_close", state.BarCloseTime)
			return nil
		}
		if state.Seq <= applied.Seq {
			// Refresh stored expiry, but do not re-apply an already applied seq.
			applied.ExpiresAt = state.ExpiresAt
			_ = e.st.SetAppliedState(applied)
			e.status = StateActive
			return nil
		}
		if e.halted {
			e.status = StateHalted
			return errors.New("engine halted after repeated execution failures")
		}
		e.status = StateActive
		if err := e.applyState(ctx, state, now); err != nil {
			e.fail(err)
			return err
		}
		e.consecutive = 0
		e.lastSuccess = now
		applied = statestore.AppliedState{
			StrategyID: e.cfg.StrategyID, Seq: state.Seq, BarCloseTime: state.BarCloseTime,
			ExpiresAt: state.ExpiresAt, AppliedAt: now,
		}
		if err := e.st.SetAppliedState(applied); err != nil {
			return err
		}
		if err := e.st.SetTargets(e.cfg.StrategyID, state.BarCloseTime, state.Symbols); err != nil {
			return err
		}
		e.status = StateActive
		return nil
	}

	// State fetch failed. Subscription expiry is a hard server-side stop.
	if api.IsCode(stateErr, proto.ErrSubscriptionExpired) {
		return e.handleExpired(ctx, now)
	}
	if e.expiresAt != nil && !now.Before(*e.expiresAt) {
		return e.handleExpired(ctx, now)
	}
	if !e.lastBarClose.IsZero() && now.After(e.lastBarClose.Add(time.Hour)) {
		e.status = StateStale
	}
	return stateErr
}

func (e *Engine) fail(err error) {
	e.consecutive++
	if e.consecutive >= 5 {
		e.halted = true
	}
}

func (e *Engine) validateState(s proto.StateResponse, hasApplied bool, applied statestore.AppliedState) error {
	if s.StrategyID != e.cfg.StrategyID {
		return fmt.Errorf("state strategy_id %q does not match configured %q", s.StrategyID, e.cfg.StrategyID)
	}
	if e.cfg.ExpectedVersion != "" && s.StrategyVersion != e.cfg.ExpectedVersion {
		return fmt.Errorf("state strategy_version %q does not match expected %q", s.StrategyVersion, e.cfg.ExpectedVersion)
	}
	if e.cfg.ExpectedParamsHash != "" && s.ParamsHash != e.cfg.ExpectedParamsHash {
		return fmt.Errorf("state params_hash mismatch")
	}
	if s.Seq < 0 || s.BarCloseTime.IsZero() || len(s.Symbols) == 0 {
		return errors.New("invalid state envelope")
	}
	if s.IntervalMin <= 0 {
		return errors.New("invalid interval")
	}
	if hasApplied && s.BarCloseTime.Before(applied.BarCloseTime) {
		return errors.New("state bar_close_time moved backwards")
	}
	if s.Schema == proto.SchemaETF {
		return e.validateETFActions(s.Symbols)
	}
	seen := make(map[string]bool, len(s.Symbols))
	for _, sym := range s.Symbols {
		if sym.Symbol == "" || sym.TargetPos < -1 || sym.TargetPos > 1 || sym.Weight < 0 || sym.Weight > 1 {
			return fmt.Errorf("invalid target for %q", sym.Symbol)
		}
		if seen[sym.Symbol] {
			return fmt.Errorf("duplicate symbol %q", sym.Symbol)
		}
		seen[sym.Symbol] = true
	}
	return nil
}

func (e *Engine) validateETFActions(syms []proto.SymbolTarget) error {
	seen := make(map[string]bool, len(syms))
	for _, sym := range syms {
		if sym.Symbol == "" {
			return errors.New("etf state: empty symbol")
		}
		if seen[sym.Symbol] {
			return fmt.Errorf("etf state: duplicate symbol %q", sym.Symbol)
		}
		seen[sym.Symbol] = true
		switch sym.Action {
		case proto.ActionHold:
			if sym.TargetWeight != nil && *sym.TargetWeight != 0 {
				return fmt.Errorf("etf state: hold with weight for %q", sym.Symbol)
			}
		case proto.ActionTarget:
			if sym.TargetWeight == nil {
				return fmt.Errorf("etf state: target without weight for %q", sym.Symbol)
			}
			if *sym.TargetWeight < -1 || *sym.TargetWeight > 1 {
				return fmt.Errorf("etf state: weight out of range for %q", sym.Symbol)
			}
		default:
			return fmt.Errorf("etf state: unknown action %q", sym.Action)
		}
	}
	return nil
}

func stateHash(s proto.StateResponse) string {
	// Deterministic enough for audit logging without re-marshaling maps.
	b := fmt.Sprintf("%s|%s|%d|%s", s.StrategyID, s.StrategyVersion, s.Seq, s.BarCloseTime.UTC().Format(time.RFC3339))
	h := sha256.Sum256([]byte(b))
	return hex.EncodeToString(h[:])
}

// clientID builds a deterministic <=28-char alphanumeric idempotency key.
func (e *Engine) clientID(kind string, barUnix int64, symbol string, target int, extra string) string {
	raw := fmt.Sprintf("%s|%s|%d|%s|%d|%s", e.cfg.StrategyID, kind, barUnix, symbol, target, extra)
	h := sha256.Sum256([]byte(raw))
	return "ax" + hex.EncodeToString(h[:])[:26]
}

// Snapshot is a read-only view for `axiom-client status`.
type Snapshot struct {
	StrategyID    string
	Status        string
	AppliedSeq    int64
	BarCloseTime  time.Time
	ExpiresAt     *time.Time
	GraceUntil    *time.Time
	Targets       []proto.SymbolTarget
	Positions     map[string]statestore.Position
	RecentIntents []statestore.OrderIntent
}

func (e *Engine) Snapshot(ctx context.Context) (Snapshot, error) {
	now := e.now()
	s := Snapshot{StrategyID: e.cfg.StrategyID, Status: e.status}
	if a, ok, err := e.st.GetAppliedState(e.cfg.StrategyID); err != nil {
		return s, err
	} else if ok {
		s.AppliedSeq = a.Seq
		s.BarCloseTime = a.BarCloseTime
		s.ExpiresAt = a.ExpiresAt
	}
	if s.ExpiresAt != nil {
		g := s.ExpiresAt.Add(e.graceDuration())
		s.GraceUntil = &g
		if s.Status == "" || s.Status == StateActive {
			switch {
			case now.Before(*s.ExpiresAt):
				s.Status = StateActive
			case now.Before(g):
				s.Status = StateExpiredGrace
			default:
				s.Status = StateFlattened
			}
		}
	}
	s.Targets, _ = e.st.GetTargets(e.cfg.StrategyID)
	s.Positions, _ = e.st.GetPositions(e.cfg.StrategyID)
	s.RecentIntents, _ = e.st.ListIntents(e.cfg.StrategyID, 20)
	return s, nil
}

var _ = decimal.Zero
