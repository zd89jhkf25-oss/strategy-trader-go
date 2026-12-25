package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/exchange"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
	statestore "github.com/zd89jhkf25-oss/strategy-trader-go/internal/state"
)

// partialExchange wraps fakeExchange with a scripted order status/fill so
// tests can exercise IOC partial executions (CANCELED / EXPIRED /
// PARTIALLY_FILLED with a positive filled quantity).
type partialExchange struct {
	*fakeExchange
	scripted exchange.Order
}

func (p *partialExchange) PlaceOrder(ctx context.Context, req exchange.OrderRequest) (exchange.Order, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	// The exchange only receives the executed quantity, keeping the
	// reconciliation view consistent with the scripted status.
	delta := p.scripted.FilledQty
	if req.Side == "SELL" {
		delta = delta.Neg()
	}
	p.netQty[req.Symbol] = p.netQty[req.Symbol].Add(delta)
	o := p.scripted
	o.Symbol = req.Symbol
	o.ClientOrderID = req.ClientOrderID
	o.ExchangeOrderID = "ex-" + req.ClientOrderID
	o.Side = req.Side
	o.Qty = req.Qty
	o.ReduceOnly = req.ReduceOnly
	p.orders[req.ClientOrderID] = o
	return o, nil
}

func (p *partialExchange) QueryByClientID(ctx context.Context, symbol, clientOrderID string) (exchange.Order, error) {
	o, err := p.fakeExchange.QueryByClientID(ctx, symbol, clientOrderID)
	if err != nil {
		return exchange.Order{}, err
	}
	out := p.scripted
	out.Symbol = o.Symbol
	out.ClientOrderID = o.ClientOrderID
	out.ExchangeOrderID = o.ExchangeOrderID
	out.Side = o.Side
	out.Qty = o.Qty
	out.ReduceOnly = o.ReduceOnly
	return out, nil
}

func pinnedState(seq int64, barClose time.Time, version string, syms ...proto.SymbolTarget) proto.StateResponse {
	exp := barClose.Add(24 * time.Hour)
	return proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: version, Seq: seq,
		BarCloseTime: barClose, IssuedAt: barClose, IntervalMin: 30, ExpiresAt: &exp,
		Symbols: syms,
	}
}

func newPartialEngine(t *testing.T, pe exchange.Exchange, api *fakeAPI) (*Engine, *statestore.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := statestore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := Config{StrategyID: "axiom_btc", ExchangeName: "fake", DryRun: false, MaxLeverage: 1, GraceHours: 24, OnExpire: "flatten"}
	eng, err := New(cfg, st, pe, api)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	eng.Now = func() time.Time { return now }
	api.state = pinnedState(3, now, "v1", proto.SymbolTarget{Symbol: "BTCUSDT", TargetPos: 1, Weight: 1})
	return eng, st, dir
}

func fillTotal(t *testing.T, dir string) decimal.Decimal {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "orders.jsonl"))
	if err != nil {
		t.Fatalf("read orders.jsonl: %v", err)
	}
	total := decimal.Zero
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev struct {
			Kind string `json:"kind"`
			Data struct {
				Qty string `json:"qty"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("parse jsonl line %q: %v", line, err)
		}
		if ev.Kind == "fill" {
			total = total.Add(decimal.RequireFromString(ev.Data.Qty))
		}
	}
	return total
}

// TestFixedNotionalScalesByWeight verifies the fixed-notional budget is the
// full-allocation total scaled per symbol weight, not a per-symbol stack.
func TestFixedNotionalScalesByWeight(t *testing.T) {
	eng, ex, api, clk, _ := newTestEngine(t, false, func(c *Config) {
		c.PerSymbolNotionalUSDT = decimal.NewFromInt(1000)
	})
	now := clk.Now()
	api.state = pinnedState(5, now, "v1",
		proto.SymbolTarget{Symbol: "AAAUSDT", TargetPos: 1, Weight: 0.5},
		proto.SymbolTarget{Symbol: "BTCUSDT", TargetPos: 1, Weight: 0.3},
	)
	if err := eng.Step(context.Background()); err != nil {
		t.Fatalf("step: %v", err)
	}
	// price 100: 1000*0.5/100 = 5 AAAUSDT, 1000*0.3/100 = 3 BTCUSDT.
	if got := ex.netQty["AAAUSDT"]; !got.Equal(decimal.NewFromInt(5)) {
		t.Fatalf("AAAUSDT qty = %s, want 5", got)
	}
	if got := ex.netQty["BTCUSDT"]; !got.Equal(decimal.NewFromInt(3)) {
		t.Fatalf("BTCUSDT qty = %s, want 3", got)
	}
}

// TestOpenAcceptsPartialIOCFill: an IOC order that finished CANCELED with a
// positive fill is accepted; the executed quantity becomes the position.
func TestOpenAcceptsPartialIOCFill(t *testing.T) {
	base := newFakeExchange()
	pe := &partialExchange{
		fakeExchange: base,
		scripted: exchange.Order{
			Status: "CANCELED", FilledQty: decimal.NewFromInt(5), AvgPrice: decimal.NewFromInt(100),
		},
	}
	api := &fakeAPI{}
	eng, st, _ := newPartialEngine(t, pe, api)
	if err := eng.Step(context.Background()); err != nil {
		t.Fatalf("step with partial fill: %v", err)
	}
	// equity 1000 x weight 1 / price 100 = 10 requested; 5 filled.
	// equity 1000 x weight 1 / price 100 = 10 requested; 5 filled.
	positions, err := st.GetPositions("axiom_btc")
	if err != nil {
		t.Fatal(err)
	}
	p, ok := positions["BTCUSDT"]
	if !ok {
		t.Fatalf("position missing: %+v", positions)
	}
	if p.Qty != "5" {
		t.Fatalf("position qty = %s, want 5", p.Qty)
	}
	if p.Side != 1 {
		t.Fatalf("position side = %d, want 1", p.Side)
	}
}

// TestStrategyVersionChangeBlocksEntries: a version change blocks execution
// (no new orders, position kept) instead of trading an unreviewed strategy.
func TestStrategyVersionChangeBlocksEntries(t *testing.T) {
	eng, ex, api, clk, _ := newTestEngine(t, false, nil)
	if err := eng.Step(context.Background()); err != nil {
		t.Fatalf("first step: %v", err)
	}
	if got := ex.netQty["BTCUSDT"]; got.IsZero() {
		t.Fatalf("expected initial position")
	}
	callsBefore := ex.callCount()

	now := clk.Now().Add(31 * time.Minute)
	clk.t = now
	api.state = pinnedState(2, now.Add(-time.Minute), "v2",
		proto.SymbolTarget{Symbol: "BTCUSDT", TargetPos: 0, Weight: 1})
	err := eng.Step(context.Background())
	if err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("step err = %v, want version-change error", err)
	}
	if ex.callCount() != callsBefore {
		t.Fatalf("orders placed despite version change")
	}
	if got := ex.netQty["BTCUSDT"]; got.IsZero() {
		t.Fatalf("existing position must be kept")
	}
}

// TestFillDeltaRecorded: a PARTIALLY_FILLED -> FILLED progression records
// only the incremental executed quantity (total equals the final fill).
func TestFillDeltaRecorded(t *testing.T) {
	base := newFakeExchange()
	pe := &partialExchange{fakeExchange: base}
	api := &fakeAPI{}
	eng, _, dir := newPartialEngine(t, pe, api)
	now := eng.now()
	o := exchange.Order{
		Symbol: "BTCUSDT", ClientOrderID: "c1", ExchangeOrderID: "e1", Side: "BUY",
		Qty: decimal.NewFromInt(10), FilledQty: decimal.NewFromInt(5),
		AvgPrice: decimal.NewFromInt(100), Status: "PARTIALLY_FILLED",
	}
	eng.recordOrder(o, "open", now)
	filled := o
	filled.Status = "FILLED"
	filled.FilledQty = decimal.NewFromInt(10)
	eng.recordOrder(filled, "open", now)
	total := fillTotal(t, dir)
	if !total.Equal(decimal.NewFromInt(10)) {
		t.Fatalf("fill total = %s, want 10", total)
	}
}

// TestPartialFillDoesNotDoubleEnter: after a partial IOC fill the reconciled
// position covers part of the target and the next cycle must not re-place the
// same order (no double entry).
func TestPartialFillDoesNotDoubleEnter(t *testing.T) {
	base := newFakeExchange()
	pe := &partialExchange{
		fakeExchange: base,
		scripted: exchange.Order{
			Status: "CANCELED", FilledQty: decimal.NewFromInt(5), AvgPrice: decimal.NewFromInt(100),
		},
	}
	api := &fakeAPI{}
	eng, _, _ := newPartialEngine(t, pe, api)
	if err := eng.Step(context.Background()); err != nil {
		t.Fatalf("step with partial fill: %v", err)
	}
	calls := base.callCount()
	if err := eng.Step(context.Background()); err != nil {
		t.Fatalf("second step: %v", err)
	}
	if base.callCount() != calls {
		t.Fatalf("order re-placed after partial fill; want reconciliation only")
	}
}

// TestAwaitTerminalQueriesUntilFilled: a venue that acknowledges MARKET
// orders as NEW gets polled by client id until the order fills.
func TestAwaitTerminalQueriesUntilFilled(t *testing.T) {
	base := newFakeExchange()
	// Seed the journal so the underlying lookup succeeds; the scripted query
	// answer below is what the venue actually reports.
	base.mu.Lock()
	base.orders["c9"] = exchange.Order{Symbol: "BTCUSDT", ClientOrderID: "c9", Status: "NEW"}
	base.mu.Unlock()
	// The venue's query endpoint reports the order FILLED while the placement
	// acknowledgement was only NEW.
	pe := &partialExchange{
		fakeExchange: base,
		scripted: exchange.Order{
			Symbol: "BTCUSDT", ClientOrderID: "c9", ExchangeOrderID: "e9", Side: "BUY",
			Qty: decimal.NewFromInt(1), FilledQty: decimal.NewFromInt(1),
			AvgPrice: decimal.NewFromInt(100), Status: "FILLED",
		},
	}
	api := &fakeAPI{}
	eng, _, _ := newPartialEngine(t, pe, api)
	ack := exchange.Order{Symbol: "BTCUSDT", ClientOrderID: "c9", Side: "BUY",
		Qty: decimal.NewFromInt(1), Status: "NEW"}
	got := eng.awaitOrderTerminal(context.Background(), ack)
	if got.Status != "FILLED" {
		t.Fatalf("status = %s, want FILLED", got.Status)
	}
	if !got.FilledQty.Equal(decimal.NewFromInt(1)) {
		t.Fatalf("filled = %s, want 1", got.FilledQty)
	}
}
