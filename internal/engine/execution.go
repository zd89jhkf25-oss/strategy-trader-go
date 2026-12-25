package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/exchange"
	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
	statestore "github.com/zd89jhkf25-oss/strategy-trader-go/internal/state"
)

// Same-side resize thresholds: a position is resized toward its target
// notional only when the drift exceeds resizeDriftRel of the larger side, and
// the target is capped at resizeEquityCap of equity so a fully allocated book
// keeps a margin buffer below 1x.
const (
	resizeDriftRel  = 0.10
	resizeEquityCap = 0.99
)

func (e *Engine) handleExpired(ctx context.Context, now time.Time) error {
	if e.expiresAt == nil {
		t := now
		e.expiresAt = &t
		_ = e.st.SetExpiresAt(e.cfg.StrategyID, e.expiresAt)
	}
	graceUntil := e.expiresAt.Add(e.graceDuration())
	if now.Before(graceUntil) {
		e.status = StateExpiredGrace
		return nil
	}
	if e.cfg.OnExpire == "hold" {
		e.status = StateHoldExpired
		return nil
	}
	e.status = StateFlattening
	if err := e.flattenAll(ctx, now, fmt.Sprintf("expire-%d", graceUntil.Unix())); err != nil {
		return err
	}
	e.status = StateFlattened
	return nil
}

// Flatten is the manual emergency flatten command. It always uses reduceOnly.
func (e *Engine) Flatten(ctx context.Context) error {
	now := e.now()
	return e.flattenAll(ctx, now, fmt.Sprintf("manual-%d", now.UnixNano()))
}

func (e *Engine) ensureLeverage(ctx context.Context, symbol string) error {
	if e.cfg.DryRun || e.ex == nil || e.leverageSet[symbol] {
		return nil
	}
	if err := e.ex.SetLeverage(ctx, symbol, e.cfg.MaxLeverage); err != nil {
		return err
	}
	e.leverageSet[symbol] = true
	return nil
}

func parseDec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero
	}
	return d
}

// fillAccepted reports whether an order that is not FILLED still carried a
// usable execution. IOC market orders on thin books often finish CANCELED or
// EXPIRED with a positive filled quantity; treating those as hard failures
// would dead-loop retries on the same deterministic client id.
func fillAccepted(o exchange.Order) bool {
	if o.Status == "FILLED" {
		return true
	}
	switch o.Status {
	case "CANCELED", "EXPIRED":
		return o.FilledQty.IsPositive()
	}
	return false
}

func (e *Engine) syncPositions(ctx context.Context, now time.Time) (map[string]statestore.Position, error) {
	if e.cfg.DryRun || e.ex == nil {
		m, err := e.st.GetPositions(e.cfg.StrategyID)
		if err != nil {
			return nil, err
		}
		if m == nil {
			m = map[string]statestore.Position{}
		}
		return m, nil
	}
	live, err := e.ex.Positions(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]statestore.Position, 0, len(live))
	for _, p := range live {
		if p.Side == 0 || p.Qty.IsZero() {
			continue
		}
		rows = append(rows, statestore.Position{
			Symbol: p.Symbol, Side: p.Side, Qty: p.Qty.String(),
			EntryPx: p.EntryPrice.String(), UpdatedAt: now,
		})
	}
	if err := e.st.ReconcilePositions(e.cfg.StrategyID, rows, now); err != nil {
		return nil, err
	}
	return e.st.GetPositions(e.cfg.StrategyID)
}

func (e *Engine) applyState(ctx context.Context, state proto.StateResponse, now time.Time) error {
	if state.Schema == proto.SchemaETF {
		return e.applyETFState(ctx, state, now)
	}
	positions, err := e.syncPositions(ctx, now)
	if err != nil {
		return fmt.Errorf("sync positions: %w", err)
	}
	tmap := make(map[string]proto.SymbolTarget, len(state.Symbols))
	union := make(map[string]bool)
	for _, t := range state.Symbols {
		tmap[t.Symbol] = t
		union[t.Symbol] = true
	}
	for sym, p := range positions {
		if p.Side != 0 && !parseDec(p.Qty).IsZero() {
			union[sym] = true
		}
	}
	symbols := make([]string, 0, len(union))
	for s := range union {
		symbols = append(symbols, s)
	}
	sort.Strings(symbols)

	// Compute target notionals (base sizing in USDT) and apply total risk cap.
	notionals := make(map[string]decimal.Decimal)
	needEquity := false
	for _, t := range state.Symbols {
		if t.TargetPos != 0 && e.cfg.PerSymbolNotionalUSDT.IsZero() {
			needEquity = true
			break
		}
	}
	equity := decimal.Zero
	if needEquity {
		if e.ex == nil {
			return errors.New("exchange required for equity sizing")
		}
		eq, err := e.ex.Balance(ctx)
		if err != nil {
			return fmt.Errorf("balance: %w", err)
		}
		if eq.LessThanOrEqual(decimal.Zero) {
			return errors.New("exchange equity is zero")
		}
		equity = eq
	}
	total := decimal.Zero
	for _, t := range state.Symbols {
		if t.TargetPos == 0 {
			continue
		}
		// Both sizing modes scale by the symbol's target weight: equity mode
		// uses equity × weight; fixed-notional mode treats the configured
		// amount as the full-allocation per-strategy notional, so portfolio
		// strategies cannot stack the full amount on every symbol.
		n := e.cfg.PerSymbolNotionalUSDT.Mul(decimal.NewFromFloat(t.Weight))
		if e.cfg.PerSymbolNotionalUSDT.IsZero() {
			n = equity.Mul(decimal.NewFromFloat(t.Weight))
		}
		if n.IsNegative() {
			n = decimal.Zero
		}
		notionals[t.Symbol] = n
		total = total.Add(n)
	}
	if !e.cfg.MaxTotalNotionalUSDT.IsZero() && total.GreaterThan(e.cfg.MaxTotalNotionalUSDT) && total.IsPositive() {
		factor := e.cfg.MaxTotalNotionalUSDT.Div(total)
		for sym, n := range notionals {
			notionals[sym] = n.Mul(factor)
		}
	}

	for _, sym := range symbols {
		target := 0
		hasTarget := false
		if t, ok := tmap[sym]; ok {
			target = t.TargetPos
			hasTarget = true
		}
		_ = hasTarget
		pos, ok := positions[sym]
		curSide, curQty := 0, decimal.Zero
		if ok && pos.Side != 0 {
			curSide = pos.Side
			curQty = parseDec(pos.Qty)
		}
		if curSide != 0 && curQty.IsZero() {
			curSide = 0
		}
		if curSide == target {
			if target != 0 && len(state.Symbols) > 1 && e.cfg.PerSymbolNotionalUSDT.IsZero() {
				if notional, ok := notionals[sym]; ok && notional.IsPositive() {
					if err := e.resizePosition(ctx, sym, target, curQty, pos.EntryPx, notional, state.BarCloseTime, now); err != nil {
						return err
					}
				}
			}
			continue
		}
		if curSide != 0 {
			if err := e.closePosition(ctx, sym, curSide, curQty, state.BarCloseTime, now, "rebalance"); err != nil {
				return err
			}
			positions[sym] = statestore.Position{Symbol: sym, Side: 0, Qty: "0", UpdatedAt: now}
			if target == 0 {
				continue
			}
		}
		if target == 0 {
			continue
		}
		notional, ok := notionals[sym]
		if !ok || !notional.IsPositive() {
			continue
		}
		if err := e.openPosition(ctx, sym, target, notional, state.BarCloseTime, now); err != nil {
			return err
		}
	}
	if !e.cfg.DryRun {
		if _, err := e.syncPositions(ctx, now); err != nil {
			return fmt.Errorf("post-trade sync: %w", err)
		}
	}
	return nil
}

// applyETFState drives etf-targets.v1 snapshots: hold actions leave the
// position untouched; target actions size by the policy sizing mode —
// "notional" (|weight| × configured notional) or "fixed_unit"
// (|weight| × configured base quantity).
func (e *Engine) applyETFState(ctx context.Context, state proto.StateResponse, now time.Time) error {
	sizing := ""
	if state.Policy != nil {
		sizing = state.Policy.Sizing
	}
	switch sizing {
	case "notional":
		if e.cfg.PerSymbolNotionalUSDT.IsZero() {
			return errors.New("etf notional sizing requires per-symbol notional config (axiom-client init --per-symbol-notional)")
		}
	case "fixed_unit":
		if e.cfg.FixedQtyBase.IsZero() {
			return errors.New("etf fixed_unit sizing requires fixed qty config (axiom-client init --fixed-qty)")
		}
	default:
		return fmt.Errorf("etf state without sizing policy (%q)", sizing)
	}
	positions, err := e.syncPositions(ctx, now)
	if err != nil {
		return fmt.Errorf("sync positions: %w", err)
	}
	union := make(map[string]bool)
	for _, t := range state.Symbols {
		union[t.Symbol] = true
	}
	for sym, p := range positions {
		if p.Side != 0 && !parseDec(p.Qty).IsZero() {
			union[sym] = true
		}
	}
	symbols := make([]string, 0, len(union))
	for s := range union {
		symbols = append(symbols, s)
	}
	sort.Strings(symbols)

	actions := make(map[string]proto.SymbolTarget, len(state.Symbols))
	for _, t := range state.Symbols {
		actions[t.Symbol] = t
	}
	for _, sym := range symbols {
		act, hasAct := actions[sym]
		if hasAct && act.Action == proto.ActionHold {
			continue // hold: leave any existing position untouched
		}
		target := 0
		var weight float64
		if hasAct && act.Action == proto.ActionTarget && act.TargetWeight != nil {
			weight = *act.TargetWeight
			switch {
			case weight > 0:
				target = 1
			case weight < 0:
				target = -1
			}
		}
		pos, ok := positions[sym]
		curSide, curQty := 0, decimal.Zero
		if ok && pos.Side != 0 {
			curSide = pos.Side
			curQty = parseDec(pos.Qty)
		}
		if curSide != 0 && curQty.IsZero() {
			curSide = 0
		}
		if curSide == target {
			continue // no same-side resize in v1
		}
		if curSide != 0 {
			if err := e.closePosition(ctx, sym, curSide, curQty, state.BarCloseTime, now, "rebalance"); err != nil {
				return err
			}
			positions[sym] = statestore.Position{Symbol: sym, Side: 0, Qty: "0", UpdatedAt: now}
			if target == 0 {
				continue
			}
		}
		if target == 0 {
			continue
		}
		absW := decimal.NewFromFloat(weight)
		if absW.IsNegative() {
			absW = absW.Neg()
		}
		if sizing == "fixed_unit" {
			qty := e.cfg.FixedQtyBase.Mul(absW)
			if err := e.openPositionQty(ctx, sym, target, qty, state.BarCloseTime, now); err != nil {
				return err
			}
			continue
		}
		notional := e.cfg.PerSymbolNotionalUSDT.Mul(absW)
		if err := e.openPosition(ctx, sym, target, notional, state.BarCloseTime, now); err != nil {
			return err
		}
	}
	if !e.cfg.DryRun {
		if _, err := e.syncPositions(ctx, now); err != nil {
			return fmt.Errorf("post-trade sync: %w", err)
		}
	}
	return nil
}

// openPositionQty opens with an explicit base quantity (fixed_unit sizing).
func (e *Engine) openPositionQty(ctx context.Context, symbol string, target int, qty decimal.Decimal, barClose, now time.Time) error {
	in, err := e.ex.Metadata(ctx, symbol)
	if err != nil {
		return fmt.Errorf("metadata %s: %w", symbol, err)
	}
	qty = in.RoundDownBase(qty)
	minQtyBase := in.ToBaseQty(in.MinQty)
	if qty.LessThanOrEqual(decimal.Zero) || (!minQtyBase.IsZero() && qty.LessThan(minQtyBase)) {
		e.Log.Warn("fixed-unit target below minimum quantity; skipping", "symbol", symbol, "qty", qty)
		return nil
	}
	mark, err := e.ex.MarkPrice(ctx, symbol)
	if err != nil {
		return fmt.Errorf("mark price %s: %w", symbol, err)
	}
	if in.MinNotional.IsPositive() && qty.Mul(mark).LessThan(in.MinNotional) {
		e.Log.Warn("fixed-unit target below exchange minimum notional; skipping", "symbol", symbol)
		return nil
	}
	side := "BUY"
	if target < 0 {
		side = "SELL"
	}
	clientID := e.clientID("open", barClose.Unix(), symbol, target, qty.String())
	req := exchange.OrderRequest{Symbol: symbol, Side: side, Qty: qty, ClientOrderID: clientID, ReduceOnly: false}
	if e.cfg.DryRun {
		e.dryRunOrder(req, "open", now)
		_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: symbol, Side: target, Qty: qty.String(), EntryPx: mark.String(), UpdatedAt: now})
		return nil
	}
	if err := e.ensureLeverage(ctx, symbol); err != nil {
		return err
	}
	order, err := e.placeIdempotent(ctx, req, now, "open")
	if err != nil {
		return fmt.Errorf("open %s: %w", symbol, err)
	}
	if !fillAccepted(order) {
		return fmt.Errorf("open %s order %s not filled (status %s)", symbol, order.ClientOrderID, order.Status)
	}
	filled := order.FilledQty
	if filled.IsZero() {
		filled = qty
	}
	if order.Status != "FILLED" {
		e.Log.Warn("open partially executed", "symbol", symbol, "qty", filled.String(), "status", order.Status)
	}
	_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: symbol, Side: target, Qty: filled.String(), EntryPx: order.AvgPrice.String(), UpdatedAt: now})
	return nil
}

// resizePosition moves a same-side position toward its target notional. A
// trade happens only when the notional drift exceeds resizeDriftRel of the
// larger side; the target is capped at resizeEquityCap of equity to keep a
// margin buffer below 1x. Decrease orders are reduceOnly and their failures
// propagate (they restore the risk budget); increase failures are logged and
// retried on the next bar so one broken symbol cannot block the rest of the
// portfolio.
func (e *Engine) resizePosition(ctx context.Context, symbol string, side int, curQty decimal.Decimal, entryPx string, targetNotional decimal.Decimal, barClose, now time.Time) error {
	in, err := e.ex.Metadata(ctx, symbol)
	if err != nil {
		return fmt.Errorf("metadata %s: %w", symbol, err)
	}
	mark, err := e.ex.MarkPrice(ctx, symbol)
	if err != nil || !mark.IsPositive() {
		if err == nil {
			err = errors.New("non-positive mark price")
		}
		return fmt.Errorf("mark price %s: %w", symbol, err)
	}
	want := targetNotional.Mul(decimal.NewFromFloat(resizeEquityCap))
	curNotional := curQty.Mul(mark)
	if !curNotional.IsPositive() {
		return nil
	}
	deltaNotional := want.Sub(curNotional).Abs()
	base := want
	if curNotional.GreaterThan(base) {
		base = curNotional
	}
	if !deltaNotional.Div(base).GreaterThan(decimal.NewFromFloat(resizeDriftRel)) {
		return nil
	}
	increase := want.GreaterThan(curNotional)
	deltaQty := in.RoundDownBase(deltaNotional.Div(mark))
	minQtyBase := in.ToBaseQty(in.MinQty)
	if deltaQty.LessThanOrEqual(decimal.Zero) || (!minQtyBase.IsZero() && deltaQty.LessThan(minQtyBase)) {
		e.Log.Warn("resize below minimum quantity; skipping", "symbol", symbol, "qty", deltaQty, "min_qty", minQtyBase)
		return nil
	}
	if in.MinNotional.IsPositive() && deltaQty.Mul(mark).LessThan(in.MinNotional) {
		e.Log.Warn("resize below exchange minimum notional; skipping", "symbol", symbol)
		return nil
	}
	orderSide := "BUY"
	if side < 0 {
		orderSide = "SELL"
	}
	reduce := false
	if !increase {
		orderSide = "SELL"
		if side < 0 {
			orderSide = "BUY"
		}
		reduce = true
		if !deltaQty.LessThan(curQty) {
			e.Log.Warn("resize decrease covers the whole position; skipping", "symbol", symbol)
			return nil
		}
		if !minQtyBase.IsZero() && curQty.Sub(deltaQty).LessThan(minQtyBase) {
			e.Log.Warn("resize decrease would leave dust below minimum; skipping", "symbol", symbol)
			return nil
		}
	}
	clientID := e.clientID("resize", barClose.Unix(), symbol, side, deltaQty.String())
	req := exchange.OrderRequest{Symbol: symbol, Side: orderSide, Qty: deltaQty, ClientOrderID: clientID, ReduceOnly: reduce}
	if e.cfg.DryRun {
		e.dryRunOrder(req, "resize", now)
		newEntry := mark.String()
		if !increase {
			newEntry = entryPx
		}
		e.upsertResized(symbol, side, curQty, deltaQty, increase, newEntry, now)
		return nil
	}
	if err := e.ensureLeverage(ctx, symbol); err != nil {
		return err
	}
	order, err := e.placeIdempotent(ctx, req, now, "resize")
	if err == nil && !fillAccepted(order) {
		err = fmt.Errorf("order %s not filled (status %s)", order.ClientOrderID, order.Status)
	}
	if err != nil {
		if increase {
			e.Log.Error("resize increase failed; retrying next bar", "symbol", symbol, "err", err)
			return nil
		}
		return fmt.Errorf("resize decrease %s: %w", symbol, err)
	}
	filled := order.FilledQty
	if filled.IsZero() {
		filled = deltaQty
	}
	newEntry := order.AvgPrice.String()
	if !increase {
		newEntry = entryPx
	}
	e.upsertResized(symbol, side, curQty, filled, increase, newEntry, now)
	return nil
}

func (e *Engine) upsertResized(symbol string, side int, curQty, delta decimal.Decimal, increase bool, entryPx string, now time.Time) {
	qty := curQty
	if increase {
		qty = curQty.Add(delta)
	} else {
		qty = curQty.Sub(delta)
	}
	if qty.LessThanOrEqual(decimal.Zero) {
		_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: symbol, Side: 0, Qty: "0", EntryPx: entryPx, UpdatedAt: now})
		return
	}
	_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: symbol, Side: side, Qty: qty.String(), EntryPx: entryPx, UpdatedAt: now})
}

func (e *Engine) closePosition(ctx context.Context, symbol string, curSide int, qty decimal.Decimal, barClose, now time.Time, reason string) error {
	in, err := e.ex.Metadata(ctx, symbol)
	if err != nil {
		return fmt.Errorf("metadata %s: %w", symbol, err)
	}
	baseQty := in.RoundDownBase(qty)
	if !baseQty.IsPositive() {
		return fmt.Errorf("cannot close %s: non-positive rounded quantity", symbol)
	}
	side := "SELL"
	if curSide < 0 {
		side = "BUY"
	}
	clientID := e.clientID("close", barClose.Unix(), symbol, curSide, baseQty.String())
	req := exchange.OrderRequest{Symbol: symbol, Side: side, Qty: baseQty, ClientOrderID: clientID, ReduceOnly: true}
	if e.cfg.DryRun {
		e.dryRunOrder(req, reason, now)
		_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: symbol, Side: 0, Qty: "0", UpdatedAt: now})
		return nil
	}
	if err := e.ensureLeverage(ctx, symbol); err != nil {
		return err
	}
	order, err := e.placeIdempotent(ctx, req, now, reason)
	if err != nil {
		return fmt.Errorf("close %s: %w", symbol, err)
	}
	if order.Status != "FILLED" {
		if order.FilledQty.IsPositive() {
			return fmt.Errorf("close %s partially filled (%s of %s, status %s); remainder retried next cycle", symbol, order.FilledQty.String(), baseQty.String(), order.Status)
		}
		return fmt.Errorf("close %s order %s not filled (status %s)", symbol, order.ClientOrderID, order.Status)
	}
	if err := e.verifyFlat(ctx, symbol); err != nil {
		return err
	}
	return nil
}

func (e *Engine) openPosition(ctx context.Context, symbol string, target int, notional decimal.Decimal, barClose, now time.Time) error {
	in, err := e.ex.Metadata(ctx, symbol)
	if err != nil {
		return fmt.Errorf("metadata %s: %w", symbol, err)
	}
	mark, err := e.ex.MarkPrice(ctx, symbol)
	if err != nil || !mark.IsPositive() {
		if err == nil {
			err = errors.New("non-positive mark price")
		}
		return fmt.Errorf("mark price %s: %w", symbol, err)
	}
	qty := in.RoundDownBase(notional.Div(mark))
	minQtyBase := in.ToBaseQty(in.MinQty)
	if qty.LessThanOrEqual(decimal.Zero) || (!minQtyBase.IsZero() && qty.LessThan(minQtyBase)) {
		e.Log.Warn("target notional below minimum quantity; skipping", "symbol", symbol, "qty", qty, "min_qty", minQtyBase)
		return nil
	}
	if in.MinNotional.IsPositive() && qty.Mul(mark).LessThan(in.MinNotional) {
		e.Log.Warn("target notional below exchange minimum notional; skipping", "symbol", symbol)
		return nil
	}
	side := "BUY"
	if target < 0 {
		side = "SELL"
	}
	clientID := e.clientID("open", barClose.Unix(), symbol, target, "")
	req := exchange.OrderRequest{Symbol: symbol, Side: side, Qty: qty, ClientOrderID: clientID, ReduceOnly: false}
	if e.cfg.DryRun {
		e.dryRunOrder(req, "open", now)
		_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: symbol, Side: target, Qty: qty.String(), EntryPx: mark.String(), UpdatedAt: now})
		return nil
	}
	if err := e.ensureLeverage(ctx, symbol); err != nil {
		return err
	}
	order, err := e.placeIdempotent(ctx, req, now, "open")
	if err != nil {
		return fmt.Errorf("open %s: %w", symbol, err)
	}
	if !fillAccepted(order) {
		return fmt.Errorf("open %s order %s not filled (status %s)", symbol, order.ClientOrderID, order.Status)
	}
	filled := order.FilledQty
	if filled.IsZero() {
		filled = qty
	}
	if order.Status != "FILLED" {
		e.Log.Warn("open partially executed", "symbol", symbol, "qty", filled.String(), "status", order.Status)
	}
	_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: symbol, Side: target, Qty: filled.String(), EntryPx: order.AvgPrice.String(), UpdatedAt: now})
	return nil
}

func (e *Engine) dryRunOrder(req exchange.OrderRequest, reason string, now time.Time) {
	intent := statestore.OrderIntent{
		StrategyID: e.cfg.StrategyID, ClientOrderID: req.ClientOrderID, Symbol: req.Symbol,
		Side: req.Side, Qty: req.Qty.String(), ReduceOnly: req.ReduceOnly, Reason: reason,
		Status: "DRY_RUN", CreatedAt: now, UpdatedAt: now,
	}
	_ = e.st.UpsertIntent(intent)
}

func (e *Engine) verifyFlat(ctx context.Context, symbol string) error {
	live, err := e.ex.Positions(ctx)
	if err != nil {
		return fmt.Errorf("verify flat %s: %w", symbol, err)
	}
	for _, p := range live {
		if p.Symbol == symbol && p.Side != 0 && !p.Qty.IsZero() {
			return fmt.Errorf("position %s still open after reduceOnly close", symbol)
		}
	}
	return nil
}

func (e *Engine) placeIdempotent(ctx context.Context, req exchange.OrderRequest, now time.Time, reason string) (exchange.Order, error) {
	// 1) Always query by deterministic client order id first.
	existing, qerr := e.ex.QueryByClientID(ctx, req.Symbol, req.ClientOrderID)
	if qerr == nil {
		e.recordOrder(existing, reason, now)
		return existing, nil
	}
	if !exchange.IsNotFound(qerr) {
		return exchange.Order{}, fmt.Errorf("query by client id: %w", qerr)
	}
	// If a previous attempt is uncertain, wait briefly and requery before resending.
	if prev, ok, err := e.st.GetIntent(e.cfg.StrategyID, req.ClientOrderID); err == nil && ok {
		if (prev.Status == "SUBMITTING" || prev.Status == "UNKNOWN") && now.Sub(prev.UpdatedAt) < 10*time.Second {
			return exchange.Order{}, fmt.Errorf("prior order attempt %s is uncertain; reconciling before retry", req.ClientOrderID)
		}
	}
	prev, existed, _ := e.st.GetIntent(e.cfg.StrategyID, req.ClientOrderID)
	intent := statestore.OrderIntent{
		StrategyID: e.cfg.StrategyID, ClientOrderID: req.ClientOrderID, Symbol: req.Symbol,
		Side: req.Side, Qty: req.Qty.String(), ReduceOnly: req.ReduceOnly, Reason: reason,
		Status: "SUBMITTING", CreatedAt: now, UpdatedAt: now,
	}
	if existed {
		intent.CreatedAt = prev.CreatedAt
	}
	if err := e.st.UpsertIntent(intent); err != nil {
		return exchange.Order{}, err
	}
	order, err := e.ex.PlaceOrder(ctx, req)
	if err == nil {
		// Futures venues acknowledge MARKET orders with a non-terminal
		// status (NEW) while the matcher works; wait briefly for the terminal
		// state so callers see fills within this cycle instead of erroring
		// and re-entering on the next poll.
		order = e.awaitOrderTerminal(ctx, order)
		e.recordOrder(order, reason, now)
		return order, nil
	}
	if exchange.IsRetryable(err) {
		// Network/timeout: query before treating as failed.
		if found, qe := e.ex.QueryByClientID(ctx, req.Symbol, req.ClientOrderID); qe == nil {
			e.recordOrder(found, reason, now)
			return found, nil
		} else if !exchange.IsNotFound(qe) {
			return exchange.Order{}, qe
		}
		intent.Status = "UNKNOWN"
		intent.UpdatedAt = now
		_ = e.st.UpsertIntent(intent)
		return exchange.Order{}, fmt.Errorf("order %s state uncertain (retryable): %w", req.ClientOrderID, err)
	}
	intent.Status = "REJECTED"
	intent.UpdatedAt = now
	_ = e.st.UpsertIntent(intent)
	return exchange.Order{}, err
}

// orderTerminal reports whether the status is final.
func orderTerminal(status string) bool {
	switch status {
	case "FILLED", "CANCELED", "EXPIRED", "REJECTED":
		return true
	}
	return false
}

// awaitOrderTerminal polls the exchange by client id until the order reaches
// a terminal status or the wait budget is exhausted; the last observed state
// is returned either way.
func (e *Engine) awaitOrderTerminal(ctx context.Context, order exchange.Order) exchange.Order {
	if orderTerminal(order.Status) || e.cfg.DryRun {
		return order
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		time.Sleep(500 * time.Millisecond)
		o, err := e.ex.QueryByClientID(ctx, order.Symbol, order.ClientOrderID)
		if err == nil {
			order = o
			if orderTerminal(o.Status) {
				return o
			}
		}
		if time.Now().After(deadline) {
			return order
		}
	}
}

func (e *Engine) recordOrder(order exchange.Order, reason string, now time.Time) {
	prev, existed, _ := e.st.GetIntent(e.cfg.StrategyID, order.ClientOrderID)
	intent := statestore.OrderIntent{
		StrategyID: e.cfg.StrategyID, ClientOrderID: order.ClientOrderID, Symbol: order.Symbol,
		Side: order.Side, Qty: order.Qty.String(), ReduceOnly: order.ReduceOnly, Reason: reason,
		Status: order.Status, ExchangeOrderID: order.ExchangeOrderID,
		FilledQty: order.FilledQty.String(), AvgPrice: order.AvgPrice.String(),
		CreatedAt: now, UpdatedAt: now,
	}
	if existed {
		intent.CreatedAt = prev.CreatedAt
	}
	_ = e.st.UpsertIntent(intent)
	// Record only the newly executed quantity so a PARTIALLY_FILLED ->
	// FILLED progression does not double-count or drop the remainder.
	if order.FilledQty.IsPositive() {
		prevFilled := decimal.Zero
		if existed {
			prevFilled = parseDec(prev.FilledQty)
		}
		if !existed || order.FilledQty.GreaterThan(prevFilled) {
			delta := order.FilledQty
			if prevFilled.IsPositive() {
				delta = order.FilledQty.Sub(prevFilled)
			}
			_ = e.st.InsertFill(statestore.Fill{
				Symbol: order.Symbol, OrderID: order.ExchangeOrderID, ClientOrderID: order.ClientOrderID,
				Side: order.Side, Price: order.AvgPrice.String(), Qty: delta.String(), Time: now,
			})
		}
	}
}

func (e *Engine) flattenAll(ctx context.Context, now time.Time, seed string) error {
	positions, err := e.syncPositions(ctx, now)
	if err != nil {
		return err
	}
	symbols := make([]string, 0, len(positions))
	for sym, p := range positions {
		if p.Side != 0 && !parseDec(p.Qty).IsZero() {
			symbols = append(symbols, sym)
		}
	}
	sort.Strings(symbols)
	for _, sym := range symbols {
		p := positions[sym]
		qty := parseDec(p.Qty)
		in, err := e.ex.Metadata(ctx, sym)
		if err != nil {
			return fmt.Errorf("metadata %s: %w", sym, err)
		}
		baseQty := in.RoundDownBase(qty)
		if !baseQty.IsPositive() {
			return fmt.Errorf("flatten %s: non-positive rounded qty", sym)
		}
		side := "SELL"
		if p.Side < 0 {
			side = "BUY"
		}
		clientID := e.clientID("flatten", 0, sym, p.Side, seed+"|"+baseQty.String())
		req := exchange.OrderRequest{Symbol: sym, Side: side, Qty: baseQty, ClientOrderID: clientID, ReduceOnly: true}
		if e.cfg.DryRun {
			e.dryRunOrder(req, "flatten", now)
			_ = e.st.UpsertPosition(e.cfg.StrategyID, statestore.Position{Symbol: sym, Side: 0, Qty: "0", UpdatedAt: now})
			continue
		}
		order, err := e.placeIdempotent(ctx, req, now, "flatten")
		if err != nil {
			return fmt.Errorf("flatten %s: %w", sym, err)
		}
		if !fillAccepted(order) {
			return fmt.Errorf("flatten %s order %s not filled (status %s)", sym, order.ClientOrderID, order.Status)
		}
	}
	if e.cfg.DryRun {
		return nil
	}
	remaining, err := e.syncPositions(ctx, now)
	if err != nil {
		return err
	}
	for sym, p := range remaining {
		if p.Side != 0 && !parseDec(p.Qty).IsZero() {
			return fmt.Errorf("position %s still open after flatten", sym)
		}
	}
	return nil
}
