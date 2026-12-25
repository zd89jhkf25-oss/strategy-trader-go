package exchange

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

const gateDefaultBaseURL = "https://fx-api.gateio.ws/api/v4"

type gateAdapter struct {
	apiKey    string
	apiSecret string
	baseURL   string
	hc        *http.Client

	metaMu sync.RWMutex
	meta   map[string]Instrument
	ids    *clientIDMapper
}

func NewGate(cfg Config) Exchange {
	return &gateAdapter{
		apiKey:    cfg.APIKey,
		apiSecret: cfg.APISecret,
		baseURL:   normalizeBaseURL(cfg.BaseURL, gateDefaultBaseURL),
		hc:        ensureHTTPClient(cfg.HTTPClient),
		meta:      make(map[string]Instrument),
		ids:       newClientIDMapper(),
	}
}

func (g *gateAdapter) Name() string { return "gate" }

func gateSymbol(symbol string) string {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	if s == "" || strings.Contains(s, "_") {
		return s
	}
	if strings.HasSuffix(s, "USDT") {
		return strings.TrimSuffix(s, "USDT") + "_USDT"
	}
	return s
}

func gateToSymbol(contract string) string {
	c := strings.ToUpper(strings.TrimSpace(contract))
	if strings.HasSuffix(c, "_USDT") {
		return strings.TrimSuffix(c, "_USDT") + "USDT"
	}
	return c
}

func (g *gateAdapter) sign(method, requestPath, query, body, timestamp string) string {
	h := sha512.Sum512([]byte(body))
	hashedPayload := hex.EncodeToString(h[:])
	signString := strings.Join([]string{strings.ToUpper(method), requestPath, query, hashedPayload, timestamp}, "\n")
	mac := hmac.New(sha512.New, []byte(g.apiSecret))
	mac.Write([]byte(signString))
	return hex.EncodeToString(mac.Sum(nil))
}

func (g *gateAdapter) do(ctx context.Context, method, path string, query url.Values, body []byte, extraHeaders map[string]string) (int, []byte, error) {
	queryStr := ""
	if query != nil {
		queryStr = query.Encode()
	}
	fullURL := g.baseURL + path
	if queryStr != "" {
		fullURL += "?" + queryStr
	}
	u, err := url.Parse(fullURL)
	if err != nil {
		return 0, nil, &APIError{Code: "REQUEST", Message: err.Error()}
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := g.sign(method, u.Path, u.RawQuery, string(body), timestamp)

	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	var req *http.Request
	if reader != nil {
		req, err = http.NewRequestWithContext(ctx, method, fullURL, reader)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, fullURL, nil)
	}
	if err != nil {
		return 0, nil, &APIError{Code: "REQUEST", Message: err.Error()}
	}
	req.Header.Set("KEY", g.apiKey)
	req.Header.Set("Timestamp", timestamp)
	req.Header.Set("SIGN", signature)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	status, respBody, err := executeRequest(ctx, g.hc, req)
	if err != nil {
		return status, nil, err
	}
	if status >= 400 {
		return status, nil, parseGateError(status, respBody)
	}
	return status, respBody, nil
}

func parseGateError(status int, body []byte) *APIError {
	var e struct {
		Label   string `json:"label"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	_ = json.Unmarshal(body, &e)
	code := e.Label
	if code == "" {
		code = strconv.Itoa(status)
	}
	msg := e.Message
	if e.Detail != "" {
		if msg != "" {
			msg += ": " + e.Detail
		} else {
			msg = e.Detail
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	lower := strings.ToLower(msg)
	notFound := e.Label == "ORDER_NOT_FOUND" || status == http.StatusNotFound ||
		strings.Contains(lower, "order not found")
	retryable := isRetryableStatus(status) || isGateRetryableLabel(e.Label)
	return &APIError{Status: status, Code: code, Message: msg, Retryable: retryable, NotFound: notFound}
}

func isGateRetryableLabel(label string) bool {
	switch strings.ToUpper(label) {
	case "REQUEST_LIMIT_EXCEEDED", "INTERNAL_SERVER_ERROR", "GATEWAY_TIMEOUT", "TOO_MANY_REQUESTS":
		return true
	}
	return false
}

func (g *gateAdapter) Metadata(ctx context.Context, symbol string) (Instrument, error) {
	contractName := gateSymbol(symbol)
	g.metaMu.RLock()
	if inst, ok := g.meta[contractName]; ok {
		g.metaMu.RUnlock()
		return inst, nil
	}
	g.metaMu.RUnlock()

	path := "/futures/usdt/contracts/" + url.PathEscape(contractName)
	_, body, err := g.do(ctx, http.MethodGet, path, nil, nil, map[string]string{"X-Gate-Size-Decimal": "1"})
	if err != nil {
		return Instrument{}, err
	}
	var c struct {
		Name             string  `json:"name"`
		QuantoMultiplier flexStr `json:"quanto_multiplier"`
		Multiplier       flexStr `json:"multiplier"`
		OrderSizeMin     flexStr `json:"order_size_min"`
		OrderSizeStep    flexStr `json:"order_size_step"`
		OrderPriceRound  flexStr `json:"order_price_round"`
		TickSize         flexStr `json:"tick_size"`
		MinNotional      flexStr `json:"min_notional"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return Instrument{}, fmt.Errorf("parse gate contract %s: %w", contractName, err)
	}
	contractSize := dec(string(c.QuantoMultiplier))
	if !contractSize.IsPositive() {
		contractSize = dec(string(c.Multiplier))
	}
	if !contractSize.IsPositive() {
		return Instrument{}, fmt.Errorf("gate contract %s has no positive multiplier", contractName)
	}
	step := dec(string(c.OrderSizeStep))
	if !step.IsPositive() {
		step = dec(string(c.OrderSizeMin))
	}
	if !step.IsPositive() {
		step = decimal.NewFromInt(1)
	}
	minQty := dec(string(c.OrderSizeMin))
	if !minQty.IsPositive() {
		minQty = step
	}
	tick := dec(string(c.OrderPriceRound))
	if !tick.IsPositive() {
		tick = dec(string(c.TickSize))
	}
	exchSym := strings.TrimSpace(c.Name)
	if exchSym == "" {
		exchSym = contractName
	}
	inst := Instrument{
		Symbol:       gateToSymbol(exchSym),
		ExchangeSym:  exchSym,
		StepSize:     step,
		MinQty:       minQty,
		MinNotional:  dec(string(c.MinNotional)),
		TickSize:     tick,
		ContractSize: contractSize,
	}
	g.metaMu.Lock()
	g.meta[contractName] = inst
	g.metaMu.Unlock()
	return inst, nil
}

func (g *gateAdapter) account(ctx context.Context) (struct {
	Total         flexStr  `json:"total"`
	UnrealisedPnl flexStr  `json:"unrealised_pnl"`
	InDualMode    flexBool `json:"in_dual_mode"`
}, error) {
	var out struct {
		Total         flexStr  `json:"total"`
		UnrealisedPnl flexStr  `json:"unrealised_pnl"`
		InDualMode    flexBool `json:"in_dual_mode"`
	}
	_, body, err := g.do(ctx, http.MethodGet, "/futures/usdt/accounts", nil, nil, nil)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("parse gate account: %w", err)
	}
	return out, nil
}

func (g *gateAdapter) CheckAccountMode(ctx context.Context) (bool, error) {
	acct, err := g.account(ctx)
	if err != nil {
		return false, err
	}
	return !acct.InDualMode.bool(), nil
}

func (g *gateAdapter) EnsureOneWay(ctx context.Context) error {
	oneWay, err := g.CheckAccountMode(ctx)
	if err != nil {
		return err
	}
	if !oneWay {
		return fmt.Errorf("gate account is in dual (hedge) position mode; switch to single/one-way mode before trading")
	}
	return nil
}

func (g *gateAdapter) SetLeverage(ctx context.Context, symbol string, lev int) error {
	contract := gateSymbol(symbol)
	path := fmt.Sprintf("/futures/usdt/positions/%s/set_leverage", url.PathEscape(contract))
	query := url.Values{}
	query.Set("leverage", strconv.Itoa(lev))
	query.Set("margin_mode", "cross")
	_, _, err := g.do(ctx, http.MethodPost, path, query, nil, nil)
	return err
}

func (g *gateAdapter) Balance(ctx context.Context) (decimal.Decimal, error) {
	acct, err := g.account(ctx)
	if err != nil {
		return decimal.Zero, err
	}
	total := dec(string(acct.Total))
	upl := dec(string(acct.UnrealisedPnl))
	return total.Add(upl), nil
}

func (g *gateAdapter) Positions(ctx context.Context) ([]Position, error) {
	_, body, err := g.do(ctx, http.MethodGet, "/futures/usdt/positions", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Contract   string  `json:"contract"`
		Size       flexStr `json:"size"`
		EntryPrice flexStr `json:"entry_price"`
		Mode       string  `json:"mode"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parse gate positions: %w", err)
	}
	instByContract := make(map[string]Instrument)
	out := make([]Position, 0, len(rows))
	for _, r := range rows {
		size := dec(string(r.Size))
		if size.IsZero() {
			continue
		}
		inst, ok := instByContract[r.Contract]
		if !ok {
			inst, err = g.Metadata(ctx, gateToSymbol(r.Contract))
			if err != nil {
				return nil, err
			}
			instByContract[r.Contract] = inst
		}
		qty := absDec(size).Mul(inst.ContractSize)
		side := 1
		switch strings.ToLower(r.Mode) {
		case "dual_long":
			side = 1
		case "dual_short":
			side = -1
		default:
			if size.IsNegative() {
				side = -1
			}
		}
		out = append(out, Position{Symbol: gateToSymbol(r.Contract), Side: side, Qty: qty, EntryPrice: dec(string(r.EntryPrice))})
	}
	return out, nil
}

type gateOrder struct {
	ID         flexStr   `json:"id"`
	Contract   string    `json:"contract"`
	Size       flexStr   `json:"size"`
	Left       flexStr   `json:"left"`
	SizeLeft   flexStr   `json:"size_left"`
	Price      flexStr   `json:"price"`
	FillPrice  flexStr   `json:"fill_price"`
	AvgPrice   flexStr   `json:"avg_price"`
	Text       string    `json:"text"`
	Status     string    `json:"status"`
	FinishTime flexStr   `json:"finish_time"`
	CreateTime flexStr   `json:"create_time"`
	ReduceOnly *flexBool `json:"reduce_only"`
	Side       string    `json:"side"`
}

func mapGateStatus(status string, filled, size decimal.Decimal) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "open":
		if filled.IsPositive() && filled.LessThan(size) {
			return "PARTIALLY_FILLED"
		}
		return "NEW"
	case "partially_filled":
		return "PARTIALLY_FILLED"
	case "finished", "filled":
		if size.IsPositive() && filled.LessThan(size) {
			return "CANCELED"
		}
		return "FILLED"
	case "cancelled", "canceled":
		return "CANCELED"
	case "failed", "rejected":
		return "REJECTED"
	case "expired":
		return "EXPIRED"
	case "":
		return "NEW"
	default:
		return strings.ToUpper(status)
	}
}

func (g *gateAdapter) mapOrder(o gateOrder, contractSize decimal.Decimal, fb Order) Order {
	if contractSize.IsZero() {
		contractSize = decimal.NewFromInt(1)
	}
	size := dec(string(o.Size))
	absSize := absDec(size)
	remStr := strings.TrimSpace(string(o.Left))
	if remStr == "" {
		remStr = strings.TrimSpace(string(o.SizeLeft))
	}
	var filledContracts decimal.Decimal
	if remStr != "" {
		filledContracts = absSize.Sub(absDec(dec(remStr)))
		if filledContracts.IsNegative() {
			filledContracts = decimal.Zero
		}
	} else if st := strings.ToLower(o.Status); st == "finished" || st == "filled" {
		filledContracts = absSize
	}
	sym := fb.Symbol
	if sym == "" {
		sym = gateToSymbol(o.Contract)
	}
	exchSym := o.Contract
	if exchSym == "" {
		exchSym = gateSymbol(sym)
	}
	side := strings.ToUpper(o.Side)
	if side == "" {
		if size.IsNegative() {
			side = "SELL"
		} else if size.IsPositive() {
			side = "BUY"
		} else {
			side = fb.Side
		}
	}
	cid := g.ids.caller(o.Text, "t-")
	if cid == "" {
		cid = fb.ClientOrderID
	}
	qty := absSize.Mul(contractSize)
	if !qty.IsPositive() && fb.Qty.IsPositive() {
		qty = fb.Qty
	}
	avg := dec(string(o.FillPrice))
	if avg.IsZero() {
		avg = dec(string(o.AvgPrice))
	}
	updated := secondsTime(o.FinishTime)
	if updated.IsZero() {
		updated = secondsTime(o.CreateTime)
	}
	reduce := fb.ReduceOnly
	if o.ReduceOnly != nil {
		reduce = o.ReduceOnly.bool()
	}
	return Order{
		Symbol:          sym,
		ExchangeSym:     exchSym,
		ClientOrderID:   cid,
		ExchangeOrderID: string(o.ID),
		Side:            side,
		Qty:             qty,
		FilledQty:       filledContracts.Mul(contractSize),
		AvgPrice:        avg,
		Status:          mapGateStatus(o.Status, filledContracts, absSize),
		ReduceOnly:      reduce,
		UpdatedAt:       updated,
	}
}

func (g *gateAdapter) OpenOrders(ctx context.Context) ([]Order, error) {
	query := url.Values{}
	query.Set("status", "open")
	query.Set("limit", "100")
	_, body, err := g.do(ctx, http.MethodGet, "/futures/usdt/orders", query, nil, nil)
	if err != nil {
		return nil, err
	}
	var rows []gateOrder
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parse gate open orders: %w", err)
	}
	instByContract := make(map[string]Instrument)
	out := make([]Order, 0, len(rows))
	for _, r := range rows {
		inst, ok := instByContract[r.Contract]
		if !ok {
			inst, err = g.Metadata(ctx, gateToSymbol(r.Contract))
			if err != nil {
				return nil, err
			}
			instByContract[r.Contract] = inst
		}
		out = append(out, g.mapOrder(r, inst.ContractSize, Order{Symbol: gateToSymbol(r.Contract)}))
	}
	return out, nil
}

func gateSizeValue(d decimal.Decimal) any {
	if d.IsInteger() {
		return d.IntPart()
	}
	return json.Number(d.String())
}

func (g *gateAdapter) PlaceOrder(ctx context.Context, req OrderRequest) (Order, error) {
	side, _, err := normalizeSide(req.Side)
	if err != nil {
		return Order{}, err
	}
	inst, err := g.Metadata(ctx, req.Symbol)
	if err != nil {
		return Order{}, err
	}
	orderQty, baseQty, err := convertBaseQty(inst, req.Qty)
	if err != nil {
		return Order{}, err
	}
	signedSize := orderQty
	if side == "SELL" {
		signedSize = signedSize.Neg()
	}
	wire := g.ids.wire(req.ClientOrderID, "t-")
	payload := map[string]any{
		"contract":    inst.ExchangeSym,
		"size":        gateSizeValue(signedSize),
		"price":       "0",
		"tif":         "ioc",
		"text":        wire,
		"reduce_only": req.ReduceOnly,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Order{}, fmt.Errorf("marshal gate order: %w", err)
	}
	_, body, err := g.do(ctx, http.MethodPost, "/futures/usdt/orders", nil, raw, nil)
	if err != nil {
		return Order{}, err
	}
	var o gateOrder
	if err := json.Unmarshal(body, &o); err != nil {
		return Order{}, fmt.Errorf("parse gate order response: %w", err)
	}
	fb := Order{Symbol: inst.Symbol, ClientOrderID: req.ClientOrderID, Side: side, Qty: baseQty, ReduceOnly: req.ReduceOnly}
	return g.mapOrder(o, inst.ContractSize, fb), nil
}

// QueryByClientID resolves an order by the custom t- id. Gate accepts the
// custom id on the single-order endpoint while the order is in the book and
// for ~60s after it finishes; the recent finished-orders list is scanned as a
// fallback so retry-after-timeout recovery keeps working beyond that window.
// The list endpoint deliberately receives status=finished: it has no text
// filter, so the caller-side scan matches the exact wire id.
func (g *gateAdapter) QueryByClientID(ctx context.Context, symbol, clientOrderID string) (Order, error) {
	wire := g.ids.wire(clientOrderID, "t-")
	path := "/futures/usdt/orders/" + url.PathEscape(wire)
	status, body, err := g.do(ctx, http.MethodGet, path, nil, nil, nil)
	if err == nil {
		var o gateOrder
		if jerr := json.Unmarshal(body, &o); jerr != nil {
			return Order{}, fmt.Errorf("parse gate order: %w", jerr)
		}
		if string(o.ID) != "" || o.Contract != "" {
			return g.mapQueriedOrder(ctx, symbol, o)
		}
	} else if !IsNotFound(err) {
		return Order{}, err
	}
	query := url.Values{}
	if sym := strings.ToUpper(strings.TrimSpace(symbol)); sym != "" {
		query.Set("contract", gateSymbol(sym))
	}
	query.Set("status", "finished")
	query.Set("limit", "100")
	status, body, err = g.do(ctx, http.MethodGet, "/futures/usdt/orders", query, nil, nil)
	if err != nil {
		return Order{}, err
	}
	var rows []gateOrder
	if uerr := json.Unmarshal(body, &rows); uerr == nil {
		for _, o := range rows {
			if o.Text == wire {
				return g.mapQueriedOrder(ctx, symbol, o)
			}
		}
	}
	return Order{}, apiErrorWithNotFound(status, "ORDER_NOT_FOUND", "gate order not found")
}

func (g *gateAdapter) mapQueriedOrder(ctx context.Context, symbol string, o gateOrder) (Order, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		sym = gateToSymbol(o.Contract)
	}
	inst, err := g.Metadata(ctx, sym)
	if err != nil {
		return Order{}, err
	}
	fb := Order{Symbol: inst.Symbol, ClientOrderID: g.ids.caller(o.Text, "t-")}
	return g.mapOrder(o, inst.ContractSize, fb), nil
}

func (g *gateAdapter) Cancel(ctx context.Context, symbol, clientOrderID string) error {
	order, err := g.QueryByClientID(ctx, symbol, clientOrderID)
	if err != nil {
		return err
	}
	if order.ExchangeOrderID == "" {
		return apiErrorWithNotFound(http.StatusNotFound, "ORDER_NOT_FOUND", "gate order id is empty")
	}
	path := fmt.Sprintf("/futures/usdt/orders/%s", url.PathEscape(order.ExchangeOrderID))
	query := url.Values{}
	query.Set("contract", gateSymbol(symbol))
	_, _, err = g.do(ctx, http.MethodDelete, path, query, nil, nil)
	return err
}

func (g *gateAdapter) UserTrades(ctx context.Context, since time.Time) ([]Fill, error) {
	query := url.Values{}
	query.Set("limit", "1000")
	_, body, err := g.do(ctx, http.MethodGet, "/futures/usdt/my_trades", query, nil, nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID         flexStr `json:"id"`
		CreateTime flexStr `json:"create_time"`
		Contract   string  `json:"contract"`
		OrderID    flexStr `json:"order_id"`
		Size       flexStr `json:"size"`
		Price      flexStr `json:"price"`
		Text       string  `json:"text"`
		Fee        flexStr `json:"fee"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parse gate my_trades: %w", err)
	}
	instByContract := make(map[string]Instrument)
	out := make([]Fill, 0, len(rows))
	for _, r := range rows {
		t := secondsTime(r.CreateTime)
		if !since.IsZero() && !t.IsZero() && t.Before(since) {
			continue
		}
		inst, ok := instByContract[r.Contract]
		if !ok {
			inst, err = g.Metadata(ctx, gateToSymbol(r.Contract))
			if err != nil {
				return nil, err
			}
			instByContract[r.Contract] = inst
		}
		size := dec(string(r.Size))
		side := "BUY"
		if size.IsNegative() {
			side = "SELL"
		}
		out = append(out, Fill{
			Symbol:          gateToSymbol(r.Contract),
			ExchangeOrderID: string(r.OrderID),
			ClientOrderID:   g.ids.caller(r.Text, "t-"),
			Side:            side,
			Price:           dec(string(r.Price)),
			Qty:             absDec(size).Mul(inst.ContractSize),
			Fee:             dec(string(r.Fee)),
			Time:            t,
		})
	}
	return out, nil
}

func (g *gateAdapter) MarkPrice(ctx context.Context, symbol string) (decimal.Decimal, error) {
	query := url.Values{}
	query.Set("contract", gateSymbol(symbol))
	_, body, err := g.do(ctx, http.MethodGet, "/futures/usdt/tickers", query, nil, nil)
	if err != nil {
		return decimal.Zero, err
	}
	var rows []struct {
		MarkPrice flexStr `json:"mark_price"`
		Last      flexStr `json:"last"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return decimal.Zero, fmt.Errorf("parse gate mark price: %w", err)
	}
	if len(rows) == 0 {
		return decimal.Zero, fmt.Errorf("gate ticker for %s not found", symbol)
	}
	price := dec(string(rows[0].MarkPrice))
	if !price.IsPositive() {
		price = dec(string(rows[0].Last))
	}
	return price, nil
}
