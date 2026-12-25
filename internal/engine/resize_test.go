package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
)

func multiState(seq int64, barClose time.Time, syms ...proto.SymbolTarget) proto.StateResponse {
	exp := barClose.Add(24 * time.Hour)
	return proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: "v1", ParamsHash: "h1",
		Seq: seq, BarCloseTime: barClose, IssuedAt: barClose, IntervalMin: 30, ExpiresAt: &exp,
		Symbols: syms,
	}
}

func twoSym(btcWeight float64, btcPos int, ethWeight float64) []proto.SymbolTarget {
	return []proto.SymbolTarget{
		{Symbol: "BTCUSDT", TargetPos: btcPos, Weight: btcWeight},
		{Symbol: "ETHUSDT", TargetPos: 0, Weight: ethWeight},
	}
}

func TestResizeIncreasesSameSidePosition(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, false, nil)
	api.state = multiState(1, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 || !ex.calls[0].Qty.Equal(decimal.RequireFromString("5")) {
		t.Fatalf("open: calls=%d %+v", ex.callCount(), ex.calls)
	}

	// Redistribution raises BTC's weight from 1/2 to 1 (single active signal).
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 2 {
		t.Fatalf("expected one resize order, calls=%d", ex.callCount())
	}
	resize := ex.calls[1]
	if resize.Symbol != "BTCUSDT" || resize.Side != "BUY" || resize.ReduceOnly || !resize.Qty.Equal(decimal.RequireFromString("4.9")) {
		t.Fatalf("unexpected resize order %+v", resize)
	}
	if len(resize.ClientOrderID) > 28 || strings.ContainsAny(resize.ClientOrderID, "-_") {
		t.Fatalf("bad client id %q", resize.ClientOrderID)
	}
	positions, _ := st.GetPositions("axiom_btc")
	requireDec(t, decimal.RequireFromString(positions["BTCUSDT"].Qty), "9.9")
	if positions["BTCUSDT"].Side != 1 {
		t.Fatalf("position %+v", positions["BTCUSDT"])
	}
	applied, _, _ := st.GetAppliedState("axiom_btc")
	if applied.Seq != 2 {
		t.Fatalf("applied seq=%d", applied.Seq)
	}

	// Same weights on the next bar must not trade again (already at target).
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(3, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 2 {
		t.Fatalf("no-op bar placed extra order: calls=%d", ex.callCount())
	}
}

func TestResizeDecreaseIsReduceOnly(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, false, nil)
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("open calls=%d", ex.callCount())
	}
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 2 {
		t.Fatalf("expected one resize order, calls=%d", ex.callCount())
	}
	resize := ex.calls[1]
	if resize.Side != "SELL" || !resize.ReduceOnly || !resize.Qty.Equal(decimal.RequireFromString("5.05")) {
		t.Fatalf("unexpected decrease order %+v", resize)
	}
	positions, _ := st.GetPositions("axiom_btc")
	requireDec(t, decimal.RequireFromString(positions["BTCUSDT"].Qty), "4.95")
	if positions["BTCUSDT"].Side != 1 {
		t.Fatalf("position %+v", positions["BTCUSDT"])
	}
}

func TestResizeSkipsWithinDriftBand(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, false, nil)
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.95, 1, 0.05)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("drift inside band placed order: calls=%d", ex.callCount())
	}
	applied, _, _ := st.GetAppliedState("axiom_btc")
	if applied.Seq != 2 {
		t.Fatalf("applied seq=%d", applied.Seq)
	}
}

func TestResizeDriftThresholdBoundary(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, _ := newTestEngine(t, false, nil)
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	// want = 1000*0.99*0.91 = 900.9; drift = 99.1/1000 = 0.0991 -> skip.
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.91, 1, 0.09)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("sub-threshold drift traded: calls=%d", ex.callCount())
	}
	// want = 1000*0.99*0.90 = 891; drift = 109/1000 = 0.109 -> trade.
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(3, clk.t, twoSym(0.90, 1, 0.10)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 2 || !ex.calls[1].ReduceOnly {
		t.Fatalf("over-threshold drift did not trade: calls=%d %+v", ex.callCount(), ex.calls)
	}
}

func TestResizeSkipsBelowExchangeMinimum(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, _ := newTestEngine(t, false, nil)
	ex.balance = decimal.NewFromInt(50)
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 || !ex.calls[0].Qty.Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("open: calls=%d %+v", ex.callCount(), ex.calls)
	}
	// want = 50*0.99*0.9 = 44.55; drift 5.45/50 = 0.109 > 0.10 but the
	// 5.45 USDT delta is under the 10 USDT exchange minimum notional.
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.9, 1, 0.1)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("below-minimum resize traded: calls=%d", ex.callCount())
	}
}

func TestResizeSkipsDustResidual(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, _ := newTestEngine(t, false, nil)
	minQty, err := decimal.NewFromString("5")
	if err != nil {
		t.Fatal(err)
	}
	ex.instrument.MinQty = minQty
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	// cur 10, delta 5.05 -> residual 4.95 < minQty 5: skip rather than leave dust.
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("dust residual resize traded: calls=%d", ex.callCount())
	}
}

func TestResizeNotAppliedInPerSymbolMode(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, _ := newTestEngine(t, false, func(c *Config) {
		c.PerSymbolNotionalUSDT = decimal.NewFromInt(100)
	})
	api.state = multiState(1, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	// Fixed-notional sizing scales by weight: 100 x 0.5 / price 100 = 0.5.
	if ex.callCount() != 1 || !ex.calls[0].Qty.Equal(decimal.RequireFromString("0.5")) {
		t.Fatalf("open: calls=%d %+v", ex.callCount(), ex.calls)
	}
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("per-symbol mode resized: calls=%d", ex.callCount())
	}
}

func TestResizeDryRunSimulates(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, true, nil)
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 0 {
		t.Fatalf("dry-run placed exchange orders: %d", ex.callCount())
	}
	intents, _ := st.ListIntents("axiom_btc", 20)
	found := false
	for _, in := range intents {
		if in.Reason == "resize" {
			found = true
			if in.Status != "DRY_RUN" || !in.ReduceOnly || in.Side != "SELL" || in.Qty != "5.05" {
				t.Fatalf("unexpected resize intent %+v", in)
			}
		}
	}
	if !found {
		t.Fatalf("no resize intent recorded: %+v", intents)
	}
	positions, _ := st.GetPositions("axiom_btc")
	requireDec(t, decimal.RequireFromString(positions["BTCUSDT"].Qty), "4.95")
}

func TestResizeTimeoutReconcilesWithoutDuplicate(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, false, nil)
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	ex.timeoutOnce = true
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 2 {
		t.Fatalf("timeout retry duplicated the order: calls=%d", ex.callCount())
	}
	positions, _ := st.GetPositions("axiom_btc")
	requireDec(t, decimal.RequireFromString(positions["BTCUSDT"].Qty), "4.95")
}

func TestResizeIncreaseFailureDoesNotAbortPortfolio(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, false, nil)
	api.state = multiState(1, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	ex.rejectOrder = true
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatalf("increase rejection must not fail the step: %v", err)
	}
	if ex.callCount() != 2 {
		t.Fatalf("expected the increase attempt, calls=%d", ex.callCount())
	}
	applied, _, _ := st.GetAppliedState("axiom_btc")
	if applied.Seq != 2 {
		t.Fatalf("applied seq=%d, want 2", applied.Seq)
	}
	positions, _ := st.GetPositions("axiom_btc")
	requireDec(t, decimal.RequireFromString(positions["BTCUSDT"].Qty), "5")
}

func TestResizeDecreaseFailureIsReturned(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, false, nil)
	api.state = multiState(1, clk.t, twoSym(1.0, 1, 0)...)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	ex.rejectOrder = true
	clk.t = clk.t.Add(30 * time.Minute)
	api.state = multiState(2, clk.t, twoSym(0.5, 1, 0.5)...)
	if err := eng.Step(ctx); err == nil {
		t.Fatal("decrease rejection must surface as an error")
	}
	applied, _, _ := st.GetAppliedState("axiom_btc")
	if applied.Seq != 1 {
		t.Fatalf("applied seq=%d, want 1 (unapplied)", applied.Seq)
	}
	// Clearing the rejection lets the same seq retry and succeed.
	ex.rejectOrder = false
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 3 {
		t.Fatalf("retry calls=%d, want 3", ex.callCount())
	}
	positions, _ := st.GetPositions("axiom_btc")
	requireDec(t, decimal.RequireFromString(positions["BTCUSDT"].Qty), "4.95")
	applied, _, _ = st.GetAppliedState("axiom_btc")
	if applied.Seq != 2 {
		t.Fatalf("applied seq=%d, want 2", applied.Seq)
	}
}

func TestETFStateDoesNotResizeSameSide(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, _ := newTestEngine(t, false, func(c *Config) {
		c.PerSymbolNotionalUSDT = decimal.NewFromInt(100)
	})
	w1, w2 := 0.5, 1.0
	policy := &proto.Policy{MaxLeverage: 1, Sizing: "notional"}
	api.state = proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: "v1", ParamsHash: "h1",
		Schema: proto.SchemaETF, Seq: 1, BarCloseTime: clk.t, IssuedAt: clk.t, IntervalMin: 1440,
		ExpiresAt: func() *time.Time { e := clk.t.Add(24 * time.Hour); return &e }(),
		Policy:    policy,
		Symbols:   []proto.SymbolTarget{{Symbol: "BTCUSDT", Action: proto.ActionTarget, TargetWeight: &w1}},
	}
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("etf open calls=%d", ex.callCount())
	}
	clk.t = clk.t.Add(30 * time.Minute)
	api.state.Seq = 2
	api.state.BarCloseTime = clk.t
	api.state.IssuedAt = clk.t
	api.state.Symbols = []proto.SymbolTarget{{Symbol: "BTCUSDT", Action: proto.ActionTarget, TargetWeight: &w2}}
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("etf same-side resize placed order: calls=%d", ex.callCount())
	}
}
