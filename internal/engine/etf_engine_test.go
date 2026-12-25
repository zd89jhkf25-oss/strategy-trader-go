package engine

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
)

type exchangeRequestView struct {
	Symbol     string
	Side       string
	Qty        decimal.Decimal
	ReduceOnly bool
}

func etfState(seq int64, action string, weight float64, sizing string) proto.StateResponse {
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	var w *float64
	if action == proto.ActionTarget {
		w = &weight
	}
	return proto.StateResponse{
		StrategyID: "btc_etf_simple", StrategyVersion: "v1", ParamsHash: "h1",
		Schema: proto.SchemaETF, Seq: seq, BarCloseTime: now, IssuedAt: now,
		IntervalMin: 1440, ExpiresAt: &exp,
		Policy:  &proto.Policy{MaxLeverage: 5, GraceHours: 24, OnExpire: "flatten", Sizing: sizing},
		Symbols: []proto.SymbolTarget{{Symbol: "BTCUSDT", Action: action, TargetWeight: w}},
	}
}

func newETFTestEngine(t *testing.T, sizing string, cfgMut func(*Config)) (*Engine, *fakeExchange, *fakeAPI, *clock) {
	t.Helper()
	eng, ex, api, clk, _ := newTestEngine(t, false, func(c *Config) {
		c.StrategyID = "btc_etf_simple"
		// 0.2 × $100 mark = $20 ≥ the fixture's $10 min notional.
		c.FixedQtyBase = decimal.RequireFromString("0.2")
		c.PerSymbolNotionalUSDT = decimal.NewFromInt(1000)
		if cfgMut != nil {
			cfgMut(c)
		}
	})
	api.state = etfState(1, proto.ActionTarget, 1.0, sizing)
	return eng, ex, api, clk
}

func TestETFFixedUnitOpenFlipAndHold(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, _ := newETFTestEngine(t, "fixed_unit", nil)

	// Long one unit: qty = |1.0| × 0.2.
	api.state = etfState(1, proto.ActionTarget, 1.0, "fixed_unit")
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 || ex.calls[0].Side != "BUY" || !ex.calls[0].Qty.Equal(decimal.RequireFromString("0.2")) {
		t.Fatalf("open: %+v", ex.calls)
	}
	if ex.levSet["BTCUSDT"] != 5 {
		t.Fatalf("leverage not adopted from policy: %v", ex.levSet)
	}

	// Flip to short: close (BUY reduceOnly) then open SELL 0.2.
	api.state = etfState(2, proto.ActionTarget, -1.0, "fixed_unit")
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	calls := ex.snapshotCalls()
	if len(calls) != 3 || calls[1].Side != "SELL" || !calls[1].ReduceOnly || calls[2].Side != "SELL" || calls[2].ReduceOnly || !calls[2].Qty.Equal(decimal.RequireFromString("0.2")) {
		t.Fatalf("flip: %+v", calls)
	}

	// Hold: no orders, position untouched.
	before := ex.callCount()
	api.state = etfState(3, proto.ActionHold, 0, "fixed_unit")
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != before {
		t.Fatalf("hold must not trade: %+v", ex.snapshotCalls()[before:])
	}
	if q := ex.netQtyOf("BTCUSDT"); !q.Equal(decimal.RequireFromString("-0.2")) {
		t.Fatalf("position after hold: %s", q)
	}

	// Flat (weight 0 with action target): closes the short.
	api.state = etfState(4, proto.ActionTarget, 0.0, "fixed_unit")
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if q := ex.netQtyOf("BTCUSDT"); !q.IsZero() {
		t.Fatalf("position after flat: %s", q)
	}
}

func TestETFNotionalSizingScalesByWeight(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, _ := newETFTestEngine(t, "notional", nil)

	// weight 1.0 → notional 1000 → qty 10 @ price 100.
	api.state = etfState(1, proto.ActionTarget, 1.0, "notional")
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if !ex.calls[0].Qty.Equal(decimal.NewFromInt(10)) {
		t.Fatalf("notional open qty: %s", ex.calls[0].Qty)
	}

	// Flip to -0.6: close 10, then open 6 (0.6 × 1000 / 100).
	api.state = etfState(2, proto.ActionTarget, -0.6, "notional")
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	calls := ex.snapshotCalls()
	if len(calls) != 3 || !calls[2].Qty.Equal(decimal.NewFromInt(6)) || calls[2].Side != "SELL" {
		t.Fatalf("notional flip: %+v", calls)
	}
}

func TestETFRequiresSizingConfig(t *testing.T) {
	ctx := context.Background()
	eng, _, _, _ := newETFTestEngine(t, "fixed_unit", func(c *Config) {
		c.FixedQtyBase = decimal.Zero
	})
	if err := eng.Step(ctx); err == nil {
		t.Fatal("fixed_unit without FixedQtyBase must fail")
	}
	eng2, _, _, _ := newETFTestEngine(t, "notional", func(c *Config) {
		c.PerSymbolNotionalUSDT = decimal.Zero
	})
	if err := eng2.Step(ctx); err == nil {
		t.Fatal("notional without per-symbol notional must fail")
	}
}

func TestETFValidation(t *testing.T) {
	ctx := context.Background()
	eng, _, api, _ := newETFTestEngine(t, "fixed_unit", nil)

	bad := []proto.StateResponse{
		etfState(1, "yolo", 1.0, "fixed_unit"),
		func() proto.StateResponse {
			s := etfState(2, proto.ActionTarget, 1.0, "fixed_unit")
			s.Symbols[0].TargetWeight = nil
			return s
		}(),
		func() proto.StateResponse {
			s := etfState(3, proto.ActionHold, 0, "fixed_unit")
			w := 0.5
			s.Symbols[0].TargetWeight = &w
			return s
		}(),
		func() proto.StateResponse {
			s := etfState(4, proto.ActionTarget, 1.5, "fixed_unit")
			return s
		}(),
	}
	for i, s := range bad {
		api.state = s
		if err := eng.Step(ctx); err == nil {
			t.Fatalf("case %d must be rejected", i)
		}
	}
}

func (f *fakeExchange) snapshotCalls() []exchangeRequestView {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]exchangeRequestView, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, exchangeRequestView{Symbol: c.Symbol, Side: c.Side, Qty: c.Qty, ReduceOnly: c.ReduceOnly})
	}
	return out
}

func (f *fakeExchange) netQtyOf(symbol string) decimal.Decimal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.netQty[symbol]
}
