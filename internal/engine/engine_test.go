package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	apisrv "github.com/zd89jhkf25-oss/strategy-trader-go/internal/api"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/exchange"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
	statestore "github.com/zd89jhkf25-oss/strategy-trader-go/internal/state"
)

type fakeExchange struct {
	mu          sync.Mutex
	netQty      map[string]decimal.Decimal
	orders      map[string]exchange.Order
	calls       []exchange.OrderRequest
	balance     decimal.Decimal
	price       decimal.Decimal
	instrument  exchange.Instrument
	timeoutOnce bool
	rejectOrder bool
	levSet      map[string]int
}

func newFakeExchange() *fakeExchange {
	return &fakeExchange{
		netQty:  map[string]decimal.Decimal{},
		orders:  map[string]exchange.Order{},
		balance: decimal.NewFromInt(1000),
		price:   decimal.NewFromInt(100),
		instrument: exchange.Instrument{
			Symbol: "BTCUSDT", ExchangeSym: "BTCUSDT",
			StepSize:     decimal.RequireFromString("0.001"),
			MinQty:       decimal.RequireFromString("0.001"),
			MinNotional:  decimal.NewFromInt(10),
			TickSize:     decimal.RequireFromString("0.01"),
			ContractSize: decimal.NewFromInt(1),
		},
	}
}

func (f *fakeExchange) Name() string { return "fake" }
func (f *fakeExchange) Metadata(ctx context.Context, symbol string) (exchange.Instrument, error) {
	in := f.instrument
	in.Symbol = symbol
	in.ExchangeSym = symbol
	return in, nil
}
func (f *fakeExchange) CheckAccountMode(ctx context.Context) (bool, error) { return true, nil }
func (f *fakeExchange) EnsureOneWay(ctx context.Context) error             { return nil }
func (f *fakeExchange) SetLeverage(ctx context.Context, symbol string, lev int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.levSet == nil {
		f.levSet = map[string]int{}
	}
	f.levSet[symbol] = lev
	return nil
}
func (f *fakeExchange) Balance(ctx context.Context) (decimal.Decimal, error) { return f.balance, nil }
func (f *fakeExchange) MarkPrice(ctx context.Context, symbol string) (decimal.Decimal, error) {
	return f.price, nil
}
func (f *fakeExchange) Positions(ctx context.Context) ([]exchange.Position, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []exchange.Position
	for sym, q := range f.netQty {
		if q.IsZero() {
			continue
		}
		side := 1
		qty := q
		if q.IsNegative() {
			side = -1
			qty = q.Neg()
		}
		out = append(out, exchange.Position{Symbol: sym, Side: side, Qty: qty, EntryPrice: f.price})
	}
	return out, nil
}
func (f *fakeExchange) OpenOrders(ctx context.Context) ([]exchange.Order, error) { return nil, nil }
func (f *fakeExchange) PlaceOrder(ctx context.Context, req exchange.OrderRequest) (exchange.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.rejectOrder {
		return exchange.Order{}, &exchange.APIError{Status: 400, Code: "bad_order", Message: "rejected by exchange"}
	}
	if req.ReduceOnly {
		cur := f.netQty[req.Symbol]
		if (req.Side == "BUY" && cur.Sign() >= 0) || (req.Side == "SELL" && cur.Sign() <= 0) {
			return exchange.Order{}, &exchange.APIError{Status: 400, Code: "reduce_only_violation", Message: "would increase position"}
		}
	}
	delta := req.Qty
	if req.Side == "SELL" {
		delta = delta.Neg()
	}
	f.netQty[req.Symbol] = f.netQty[req.Symbol].Add(delta)
	ord := exchange.Order{
		Symbol: req.Symbol, ExchangeSym: req.Symbol, ClientOrderID: req.ClientOrderID,
		ExchangeOrderID: "ex-" + req.ClientOrderID, Side: req.Side, Qty: req.Qty,
		FilledQty: req.Qty, AvgPrice: f.price, Status: "FILLED", ReduceOnly: req.ReduceOnly,
		UpdatedAt: time.Now().UTC(),
	}
	f.orders[req.ClientOrderID] = ord
	if f.timeoutOnce {
		f.timeoutOnce = false
		return exchange.Order{}, &exchange.APIError{Status: 0, Code: "timeout", Message: "timeout after send", Retryable: true}
	}
	return ord, nil
}
func (f *fakeExchange) QueryByClientID(ctx context.Context, symbol, clientOrderID string) (exchange.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[clientOrderID]
	if !ok {
		return exchange.Order{}, &exchange.APIError{Status: 404, Code: "not_found", Message: "order not found", NotFound: true}
	}
	return o, nil
}
func (f *fakeExchange) Cancel(ctx context.Context, symbol, clientOrderID string) error { return nil }
func (f *fakeExchange) UserTrades(ctx context.Context, since time.Time) ([]exchange.Fill, error) {
	return nil, nil
}
func (f *fakeExchange) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeAPI struct {
	state proto.StateResponse
	err   error
}

func (f *fakeAPI) State(ctx context.Context, strategyID string) (proto.StateResponse, error) {
	if f.err != nil {
		return proto.StateResponse{}, f.err
	}
	return f.state, nil
}

type clock struct{ t time.Time }

func (c *clock) Now() time.Time { return c.t }

func newTestEngine(t *testing.T, dry bool, cfgMut func(*Config)) (*Engine, *fakeExchange, *fakeAPI, *clock, *statestore.Store) {
	t.Helper()
	st, err := statestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ex := newFakeExchange()
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	api := &fakeAPI{state: proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: "v1", ParamsHash: "h1",
		Seq: 1, BarCloseTime: now, IssuedAt: now, IntervalMin: 30, ExpiresAt: &exp,
		Symbols: []proto.SymbolTarget{{Symbol: "BTCUSDT", TargetPos: 1, Weight: 1}},
	}}
	cfg := Config{StrategyID: "axiom_btc", ExchangeName: "fake", DryRun: dry, MaxLeverage: 1, GraceHours: 24, OnExpire: "flatten"}
	if cfgMut != nil {
		cfgMut(&cfg)
	}
	eng, err := New(cfg, st, ex, api)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: now}
	eng.Now = clk.Now
	return eng, ex, api, clk, st
}

func requireDec(t *testing.T, got decimal.Decimal, want string) {
	t.Helper()
	w := decimal.RequireFromString(want)
	if !got.Equal(w) {
		t.Fatalf("decimal got %s want %s", got, want)
	}
}

func TestApplyOpenReverseIdempotency(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, false, nil)

	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("expected 1 order, got %d", ex.callCount())
	}
	if ex.calls[0].Side != "BUY" || ex.calls[0].ReduceOnly || !ex.calls[0].Qty.Equal(decimal.NewFromInt(10)) {
		t.Fatalf("unexpected open order %+v", ex.calls[0])
	}
	applied, ok, _ := st.GetAppliedState("axiom_btc")
	if !ok || applied.Seq != 1 {
		t.Fatalf("applied state %+v ok=%v", applied, ok)
	}
	// Same seq step must not resend.
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("duplicate state caused extra order: %d", ex.callCount())
	}

	// Reverse long -> short at next bar.
	clk.t = clk.t.Add(30 * time.Minute)
	exp := clk.t.Add(24 * time.Hour)
	api.state = proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: "v1", ParamsHash: "h1",
		Seq: 2, BarCloseTime: clk.t, IssuedAt: clk.t, IntervalMin: 30, ExpiresAt: &exp,
		Symbols: []proto.SymbolTarget{{Symbol: "BTCUSDT", TargetPos: -1, Weight: 1}},
	}
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 3 {
		t.Fatalf("expected close+open (3 total calls), got %d", ex.callCount())
	}
	closeReq, openReq := ex.calls[1], ex.calls[2]
	if closeReq.Side != "SELL" || !closeReq.ReduceOnly || !closeReq.Qty.Equal(decimal.NewFromInt(10)) {
		t.Fatalf("bad close order %+v", closeReq)
	}
	if openReq.Side != "SELL" || openReq.ReduceOnly || !openReq.Qty.Equal(decimal.NewFromInt(10)) {
		t.Fatalf("bad open order %+v", openReq)
	}
	if closeReq.ClientOrderID == openReq.ClientOrderID || len(openReq.ClientOrderID) > 28 || strings.ContainsAny(openReq.ClientOrderID, "-_") {
		t.Fatalf("bad client ids: %q %q", closeReq.ClientOrderID, openReq.ClientOrderID)
	}
	positions, _ := st.GetPositions("axiom_btc")
	requireDec(t, decimal.RequireFromString(positions["BTCUSDT"].Qty), "10")
	if positions["BTCUSDT"].Side != -1 {
		t.Fatalf("expected short position, got %+v", positions["BTCUSDT"])
	}
	applied, _, _ = st.GetAppliedState("axiom_btc")
	if applied.Seq != 2 {
		t.Fatalf("applied seq=%d", applied.Seq)
	}
}

func TestExpiryGraceFlattenSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	st, err := statestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ex := newFakeExchange()
	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	expires := t0.Add(30 * time.Minute)
	api := &fakeAPI{state: proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: "v1", ParamsHash: "h1", Seq: 1,
		BarCloseTime: t0, IssuedAt: t0, IntervalMin: 30, ExpiresAt: &expires,
		Symbols: []proto.SymbolTarget{{Symbol: "BTCUSDT", TargetPos: 1, Weight: 1}},
	}}
	clk := &clock{t: t0}
	cfg := Config{StrategyID: "axiom_btc", ExchangeName: "fake", MaxLeverage: 1, GraceHours: 24, OnExpire: "flatten"}
	eng, err := New(cfg, st, ex, api)
	if err != nil {
		t.Fatal(err)
	}
	eng.Now = clk.Now
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("open calls=%d", ex.callCount())
	}

	// Expired, inside 24h grace: no new orders, positions preserved.
	clk.t = expires.Add(1 * time.Hour)
	api.err = &apisrv.APIError{Status: 403, Code: proto.ErrSubscriptionExpired, Message: "expired"}
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if eng.Status() != StateExpiredGrace {
		t.Fatalf("status=%s", eng.Status())
	}
	if ex.callCount() != 1 {
		t.Fatalf("grace period should not trade; calls=%d", ex.callCount())
	}
	positions, _ := st.GetPositions("axiom_btc")
	if positions["BTCUSDT"].Side != 1 {
		t.Fatalf("position should be preserved during grace: %+v", positions["BTCUSDT"])
	}

	// Simulate restart after grace period: expiry is persisted, so it flattens immediately.
	clk.t = expires.Add(25 * time.Hour)
	eng2, err := New(cfg, st, ex, api)
	if err != nil {
		t.Fatal(err)
	}
	eng2.Now = clk.Now
	if err := eng2.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if eng2.Status() != StateFlattened {
		t.Fatalf("status=%s", eng2.Status())
	}
	if ex.callCount() != 2 {
		t.Fatalf("expected one reduceOnly flatten call, total=%d", ex.callCount())
	}
	fl := ex.calls[1]
	if fl.Side != "SELL" || !fl.ReduceOnly || !fl.Qty.Equal(decimal.NewFromInt(10)) {
		t.Fatalf("bad flatten order %+v", fl)
	}
	positions, _ = st.GetPositions("axiom_btc")
	if positions["BTCUSDT"].Side != 0 || !decimal.RequireFromString(positions["BTCUSDT"].Qty).IsZero() {
		t.Fatalf("position should be flat: %+v", positions["BTCUSDT"])
	}

	// Another step must not resend flatten.
	if err := eng2.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 2 {
		t.Fatalf("flatten order resent: calls=%d", ex.callCount())
	}
}

func TestExpiryShortFlattenAndHoldOption(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	exp := t0.Add(10 * time.Minute)

	// Hold option: after grace, no reduceOnly orders and position stays short.
	st, _ := statestore.Open(t.TempDir())
	defer st.Close()
	ex := newFakeExchange()
	api := &fakeAPI{state: proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: "v1", ParamsHash: "h1", Seq: 1,
		BarCloseTime: t0, IssuedAt: t0, IntervalMin: 30, ExpiresAt: &exp,
		Symbols: []proto.SymbolTarget{{Symbol: "BTCUSDT", TargetPos: -1, Weight: 1}},
	}}
	clk := &clock{t: t0}
	eng, _ := New(Config{StrategyID: "axiom_btc", ExchangeName: "fake", MaxLeverage: 1, GraceHours: 24, OnExpire: "hold"}, st, ex, api)
	eng.Now = clk.Now
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 || ex.calls[0].Side != "SELL" {
		t.Fatalf("expected short open, calls=%+v", ex.calls)
	}
	clk.t = exp.Add(25 * time.Hour)
	api.err = &apisrv.APIError{Status: 403, Code: proto.ErrSubscriptionExpired}
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if eng.Status() != StateHoldExpired || ex.callCount() != 1 {
		t.Fatalf("hold option status=%s calls=%d", eng.Status(), ex.callCount())
	}

	// Flatten option for short uses BUY reduceOnly.
	st2, _ := statestore.Open(t.TempDir())
	defer st2.Close()
	api2 := &fakeAPI{state: api.state}
	api2.state.ExpiresAt = &exp
	ex2 := newFakeExchange()
	clk2 := &clock{t: t0}
	eng2, _ := New(Config{StrategyID: "axiom_btc", ExchangeName: "fake", MaxLeverage: 1, GraceHours: 24, OnExpire: "flatten"}, st2, ex2, api2)
	eng2.Now = clk2.Now
	if err := eng2.Step(ctx); err != nil {
		t.Fatal(err)
	}
	clk2.t = exp.Add(25 * time.Hour)
	api2.err = &apisrv.APIError{Status: 403, Code: proto.ErrSubscriptionExpired}
	if err := eng2.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex2.callCount() != 2 || ex2.calls[1].Side != "BUY" || !ex2.calls[1].ReduceOnly {
		t.Fatalf("expected BUY reduceOnly flatten, calls=%+v", ex2.calls)
	}
}

func TestStaleStateBlocksEntries(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, _ := newTestEngine(t, false, nil)
	oldBar := clk.t.Add(-3 * time.Hour)
	exp := clk.t.Add(24 * time.Hour)
	api.state.BarCloseTime = oldBar
	api.state.IssuedAt = oldBar
	api.state.ExpiresAt = &exp
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if eng.Status() != StateStale || ex.callCount() != 0 {
		t.Fatalf("stale state status=%s calls=%d", eng.Status(), ex.callCount())
	}
}

func TestDryRunDoesNotPlaceOrders(t *testing.T) {
	ctx := context.Background()
	eng, ex, api, clk, st := newTestEngine(t, true, nil)
	exp := clk.t.Add(10 * time.Minute)
	api.state.ExpiresAt = &exp
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 0 {
		t.Fatalf("dry run placed exchange orders: %d", ex.callCount())
	}
	applied, ok, _ := st.GetAppliedState("axiom_btc")
	if !ok || applied.Seq != 1 {
		t.Fatalf("dry run applied state %+v ok=%v", applied, ok)
	}
	intents, _ := st.ListIntents("axiom_btc", 10)
	if len(intents) != 1 || intents[0].Status != "DRY_RUN" {
		t.Fatalf("dry-run intents %+v", intents)
	}
	pos, _ := st.GetPositions("axiom_btc")
	if pos["BTCUSDT"].Side != 1 {
		t.Fatalf("dry-run simulated position %+v", pos["BTCUSDT"])
	}
	// Expire past grace: simulated flatten only.
	api.err = &apisrv.APIError{Status: 403, Code: proto.ErrSubscriptionExpired}
	clk.t = exp.Add(25 * time.Hour)
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 0 {
		t.Fatalf("dry run flatten placed exchange orders")
	}
	pos, _ = st.GetPositions("axiom_btc")
	if pos["BTCUSDT"].Side != 0 {
		t.Fatalf("dry-run flatten did not flatten simulated position: %+v", pos["BTCUSDT"])
	}
}

func TestRiskCapsVersionCheckAndTimeoutReconcile(t *testing.T) {
	ctx := context.Background()
	// Total notional cap scales equity sizing 1000 -> 500 => qty 5.
	eng, ex, _, _, _ := newTestEngine(t, false, func(c *Config) {
		c.MaxTotalNotionalUSDT = decimal.NewFromInt(500)
	})
	if err := eng.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if ex.callCount() != 1 || !ex.calls[0].Qty.Equal(decimal.NewFromInt(5)) {
		t.Fatalf("risk cap not applied: calls=%+v", ex.calls)
	}

	// Version mismatch rejects state without trading.
	eng2, ex2, _, _, _ := newTestEngine(t, false, func(c *Config) { c.ExpectedVersion = "v2" })
	if err := eng2.Step(ctx); err == nil {
		t.Fatal("expected version mismatch error")
	}
	if ex2.callCount() != 0 {
		t.Fatal("version mismatch traded")
	}

	// Timeout after exchange stored the order: engine queries by client id and succeeds once.
	eng3, ex3, _, _, st3 := newTestEngine(t, false, nil)
	ex3.timeoutOnce = true
	if err := eng3.Step(ctx); err != nil {
		t.Fatalf("timeout reconcile failed: %v", err)
	}
	if len(ex3.calls) != 1 {
		t.Fatalf("expected exactly one PlaceOrder call, got %d", len(ex3.calls))
	}
	applied, ok, _ := st3.GetAppliedState("axiom_btc")
	if !ok || applied.Seq != 1 {
		t.Fatalf("state not applied after reconcile %+v", applied)
	}
}
