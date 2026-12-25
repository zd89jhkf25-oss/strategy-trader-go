// Package state persists the trader's local state in plain JSON files:
// applied signal cursor, targets, positions, order intents and a compact
// signal log. Everything is written atomically (temp file + rename) so a
// crash never leaves a half-written state behind. Order events are also
// appended to orders.jsonl for a human-readable audit trail.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
)

type AppliedState struct {
	StrategyID   string     `json:"strategy_id"`
	Seq          int64      `json:"seq"`
	BarCloseTime time.Time  `json:"bar_close_time"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	AppliedAt    time.Time  `json:"applied_at"`
}

type Position struct {
	Symbol    string    `json:"symbol"`
	Side      int       `json:"side"` // -1,0,1
	Qty       string    `json:"qty"`
	EntryPx   string    `json:"entry_px"`
	UpdatedAt time.Time `json:"updated_at"`
}

type OrderIntent struct {
	StrategyID      string    `json:"strategy_id"`
	ClientOrderID   string    `json:"client_order_id"`
	Symbol          string    `json:"symbol"`
	Side            string    `json:"side"` // BUY/SELL
	Qty             string    `json:"qty"`
	ReduceOnly      bool      `json:"reduce_only"`
	Reason          string    `json:"reason"`
	Status          string    `json:"status"`
	ExchangeOrderID string    `json:"exchange_order_id,omitempty"`
	FilledQty       string    `json:"filled_qty,omitempty"`
	AvgPrice        string    `json:"avg_price,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type Fill struct {
	Symbol        string    `json:"symbol"`
	OrderID       string    `json:"order_id"`
	ClientOrderID string    `json:"client_order_id"`
	Side          string    `json:"side"`
	Price         string    `json:"price"`
	Qty           string    `json:"qty"`
	Time          time.Time `json:"time"`
}

type signalLog struct {
	Seq        int64     `json:"seq"`
	BarClose   time.Time `json:"bar_close"`
	ReceivedAt time.Time `json:"received_at"`
	Verified   bool      `json:"verified"`
	Hash       string    `json:"hash,omitempty"`
}

type model struct {
	Applied   *AppliedState           `json:"applied,omitempty"`
	Targets   []proto.SymbolTarget    `json:"targets,omitempty"`
	Positions map[string]Position     `json:"positions"`
	Intents   map[string]*OrderIntent `json:"intents"`
	Signals   []signalLog             `json:"signals,omitempty"`
	ExpiresAt *time.Time              `json:"expires_at,omitempty"`
	// StrategyVersion pins the first observed server strategy version. A
	// later change blocks new entries until the operator reviews and resets
	// the profile state.
	StrategyVersion string `json:"strategy_version,omitempty"`
}

const (
	maxIntents = 400
	maxSignals = 200
)

// Store is the JSON-file local state store.
type Store struct {
	mu       sync.Mutex
	dir      string
	m        model
	eventLog *os.File
}

// Open loads (or initializes) the state under dir. Data lives in
// <dir>/state.json; order events append to <dir>/orders.jsonl.
func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("empty state dir")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, m: model{Positions: map[string]Position{}, Intents: map[string]*OrderIntent{}}}
	b, err := os.ReadFile(s.path())
	if err == nil && len(b) > 0 {
		if err := json.Unmarshal(b, &s.m); err != nil {
			return nil, fmt.Errorf("parse state file %s: %w", s.path(), err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.m.Positions == nil {
		s.m.Positions = map[string]Position{}
	}
	if s.m.Intents == nil {
		s.m.Intents = map[string]*OrderIntent{}
	}
	f, err := os.OpenFile(filepath.Join(dir, "orders.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	s.eventLog = f
	return s, nil
}

func (s *Store) path() string { return filepath.Join(s.dir, "state.json") }

// saveLocked atomically rewrites state.json. Caller holds the mutex.
func (s *Store) saveLocked() error {
	b, err := json.MarshalIndent(&s.m, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path())
}

type eventKind string

const (
	eventOrder eventKind = "order"
	eventFill  eventKind = "fill"
)

type event struct {
	Kind eventKind `json:"kind"`
	At   time.Time `json:"at"`
	Data any       `json:"data"`
}

// appendLocked writes one JSONL event; failures are reported but never block
// trading logic (the state.json write below is the source of truth).
func (s *Store) appendLocked(kind eventKind, data any, at time.Time) {
	if s.eventLog == nil {
		return
	}
	b, err := json.Marshal(event{Kind: kind, At: at, Data: data})
	if err != nil {
		return
	}
	_, _ = s.eventLog.Write(append(b, '\n'))
}

func (s *Store) Close() error {
	if s.eventLog != nil {
		return s.eventLog.Close()
	}
	return nil
}

func (s *Store) GetAppliedState(strategyID string) (AppliedState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m.Applied == nil || s.m.Applied.StrategyID != strategyID {
		return AppliedState{}, false, nil
	}
	return *s.m.Applied, true, nil
}

func (s *Store) SetAppliedState(a AppliedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m.Applied = &a
	return s.saveLocked()
}

func (s *Store) SetTargets(strategyID string, barClose time.Time, targets []proto.SymbolTarget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]proto.SymbolTarget, len(targets))
	copy(cp, targets)
	s.m.Targets = cp
	return s.saveLocked()
}

func (s *Store) GetTargets(strategyID string) ([]proto.SymbolTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]proto.SymbolTarget, len(s.m.Targets))
	copy(out, s.m.Targets)
	return out, nil
}

func (s *Store) UpsertPosition(strategyID string, p Position) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m.Positions[p.Symbol] = p
	return s.saveLocked()
}

func (s *Store) GetPositions(strategyID string) (map[string]Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Position, len(s.m.Positions))
	for k, v := range s.m.Positions {
		out[k] = v
	}
	return out, nil
}

// ReconcilePositions replaces stored positions with the exchange snapshot,
// setting missing symbols flat.
func (s *Store) ReconcilePositions(strategyID string, live []Position, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for _, p := range live {
		seen[p.Symbol] = true
		s.m.Positions[p.Symbol] = p
	}
	for sym, p := range s.m.Positions {
		if !seen[sym] && (p.Side != 0 || p.Qty != "0") {
			s.m.Positions[sym] = Position{Symbol: sym, Side: 0, Qty: "0", UpdatedAt: now}
		}
	}
	return s.saveLocked()
}

func (s *Store) GetIntent(strategyID, clientOrderID string) (OrderIntent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok := s.m.Intents[clientOrderID]
	if !ok || i.StrategyID != strategyID {
		return OrderIntent{}, false, nil
	}
	return *i, true, nil
}

func (s *Store) UpsertIntent(i OrderIntent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.m.Intents[i.ClientOrderID]; ok && prev.CreatedAt == i.CreatedAt {
		i.CreatedAt = prev.CreatedAt
	}
	cp := i
	s.m.Intents[i.ClientOrderID] = &cp
	s.trimIntentsLocked()
	if i.Status == "FILLED" || i.Status == "REJECTED" || i.Status == "DRY_RUN" {
		s.appendLocked(eventOrder, cp, i.UpdatedAt)
	}
	return s.saveLocked()
}

// trimIntentsLocked keeps the newest maxIntents intents so the JSON file
// cannot grow without bound; orders.jsonl keeps the full history.
func (s *Store) trimIntentsLocked() {
	if len(s.m.Intents) <= maxIntents {
		return
	}
	ids := make([]string, 0, len(s.m.Intents))
	for id := range s.m.Intents {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool {
		return s.m.Intents[ids[a]].CreatedAt.After(s.m.Intents[ids[b]].CreatedAt)
	})
	for _, id := range ids[maxIntents:] {
		delete(s.m.Intents, id)
	}
}

func (s *Store) InsertFill(f Fill) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendLocked(eventFill, f, f.Time)
	return nil
}

func (s *Store) LogSignal(strategyID string, seq int64, barClose, received time.Time, verified bool, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := signalLog{Seq: seq, BarClose: barClose, ReceivedAt: received, Verified: verified, Hash: hash}
	replaced := false
	for i := range s.m.Signals {
		if s.m.Signals[i].Seq == seq {
			s.m.Signals[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		s.m.Signals = append(s.m.Signals, entry)
	}
	if len(s.m.Signals) > maxSignals {
		s.m.Signals = s.m.Signals[len(s.m.Signals)-maxSignals:]
	}
	return s.saveLocked()
}

func (s *Store) ListIntents(strategyID string, limit int) ([]OrderIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	out := make([]OrderIntent, 0, len(s.m.Intents))
	for _, i := range s.m.Intents {
		if i.StrategyID != strategyID {
			continue
		}
		out = append(out, *i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.After(out[b].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Store) SetExpiresAt(strategyID string, t *time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m.ExpiresAt = t
	return s.saveLocked()
}

// GetStrategyVersion returns the pinned strategy version ("" if none seen).
func (s *Store) GetStrategyVersion(strategyID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m.StrategyVersion, nil
}

// SetStrategyVersion pins the strategy version once; later calls that would
// change it are rejected so the pin survives restarts.
func (s *Store) SetStrategyVersion(strategyID, version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m.StrategyVersion != "" && s.m.StrategyVersion != version {
		return fmt.Errorf("strategy version already pinned as %q", s.m.StrategyVersion)
	}
	if s.m.StrategyVersion == version {
		return nil
	}
	s.m.StrategyVersion = version
	return s.saveLocked()
}

func (s *Store) GetExpiresAt(strategyID string) (*time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m.ExpiresAt, nil
}
