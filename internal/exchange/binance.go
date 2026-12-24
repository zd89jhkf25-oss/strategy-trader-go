package exchange

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"
)

const (
	binanceDefaultBaseURL = "https://fapi.binance.com"
	binanceRecvWindow     = "5000"
)

type binanceAdapter struct {
	apiKey      string
	apiSecret   string
	baseURL     string
	spotBaseURL string
	hc          *http.Client

	metaMu sync.RWMutex
	meta   map[string]Instrument
	ids    *clientIDMapper

	timeOffset atomic.Int64 // fapi server-time minus local, ms; set by SyncTime
}

func NewBinance(cfg Config) Exchange {
	return &binanceAdapter{
		apiKey:      cfg.APIKey,
		apiSecret:   cfg.APISecret,
		baseURL:     normalizeBaseURL(cfg.BaseURL, binanceDefaultBaseURL),
		spotBaseURL: binanceDefaultSpotBaseURL,
		hc:          ensureHTTPClient(cfg.HTTPClient),
		meta:        make(map[string]Instrument),
		ids:         newClientIDMapper(),
	}
}

func (b *binanceAdapter) Name() string { return "binance" }

func (b *binanceAdapter) sign(query string) string {
	mac := hmac.New(sha256.New, []byte(b.apiSecret))
	mac.Write([]byte(query))
	return hex.EncodeToString(mac.Sum(nil))
}

func (b *binanceAdapter) do(ctx context.Context, method, path string, params url.Values, signed bool) (int, []byte, error) {
	q := url.Values{}
	for k, vs := range params {
		q[k] = append([]string(nil), vs...)
	}
	if signed {
		q.Set("recvWindow", binanceRecvWindow)
		q.Set("timestamp", strconv.FormatInt(b.calibratedNowMs(), 10))
	}
	query := q.Encode()
	fullURL := b.baseURL + path
	if query != "" {
		fullURL += "?" + query
	}
	if signed {
		fullURL += "&signature=" + b.sign(query)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, nil)
	if err != nil {
		return 0, nil, &APIError{Code: "REQUEST", Message: err.Error()}
	}
	if signed {
		req.Header.Set("X-MBX-APIKEY", b.apiKey)
	}
	status, body, err := executeRequest(ctx, b.hc, req)
	if err != nil {
		return status, nil, err
	}
	if status >= 400 {
		return status, nil, parseBinanceError(status, body)
	}
	var probe struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.Code < 0 && probe.Msg != "" {
		return status, nil, parseBinanceError(status, body)
	}
	return status, body, nil
}

func parseBinanceError(status int, body []byte) *APIError {
	var e struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(body, &e)
	code := strconv.Itoa(e.Code)
	if e.Code == 0 {
		code = strconv.Itoa(status)
	}
	msg := e.Msg
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	lower := strings.ToLower(msg)
	notFound := e.Code == -2013 || e.Code == -2011 || status == http.StatusNotFound ||
		strings.Contains(lower, "order does not exist") ||
		strings.Contains(lower, "unknown order")
	retryable := isRetryableStatus(status) || isBinanceRetryableCode(e.Code)
	return &APIError{Status: status, Code: code, Message: msg, Retryable: retryable, NotFound: notFound}
}

func isBinanceRetryableCode(code int) bool {
	switch code {
	case -1000, -1001, -1003, -1006, -1007, -1008, -1015:
		return true
	}
	return false
}

func (b *binanceAdapter) Metadata(ctx context.Context, symbol string) (Instrument, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	b.metaMu.RLock()
	if inst, ok := b.meta[sym]; ok {
		b.metaMu.RUnlock()
		return inst, nil
	}
	b.metaMu.RUnlock()

	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/exchangeInfo", nil, false)
	if err != nil {
		return Instrument{}, err
	}
	var info struct {
		Symbols []struct {
			Symbol  string `json:"symbol"`
			Filters []struct {
				FilterType  string `json:"filterType"`
				StepSize    string `json:"stepSize"`
				MinQty      string `json:"minQty"`
				TickSize    string `json:"tickSize"`
				Notional    string `json:"notional"`
				MinNotional string `json:"minNotional"`
			} `json:"filters"`
		} `json:"symbols"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return Instrument{}, fmt.Errorf("parse binance exchangeInfo: %w", err)
	}
	found := false
	inst := Instrument{Symbol: sym, ExchangeSym: sym, ContractSize: decimal.NewFromInt(1)}
	for _, s := range info.Symbols {
		if s.Symbol != sym {
			continue
		}
		found = true
		for _, f := range s.Filters {
			switch strings.ToUpper(f.FilterType) {
			case "LOT_SIZE":
				inst.StepSize = dec(f.StepSize)
				inst.MinQty = dec(f.MinQty)
			case "PRICE_FILTER":
				inst.TickSize = dec(f.TickSize)
			case "MIN_NOTIONAL":
				if strings.TrimSpace(f.Notional) != "" {
					inst.MinNotional = dec(f.Notional)
				} else {
					inst.MinNotional = dec(f.MinNotional)
				}
			}
		}
		break
	}
	if !found {
		return Instrument{}, &APIError{Status: 200, Code: "SYMBOL_NOT_FOUND", Message: fmt.Sprintf("binance symbol %s not found", sym), NotFound: true}
	}
	b.metaMu.Lock()
	b.meta[sym] = inst
	b.metaMu.Unlock()
	return inst, nil
}

func (b *binanceAdapter) CheckAccountMode(ctx context.Context) (bool, error) {
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/positionSide/dual", nil, true)
	if err != nil {
		return false, err
	}
	var resp struct {
		DualSidePosition flexBool `json:"dualSidePosition"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return false, fmt.Errorf("parse binance position mode: %w", err)
	}
	return !resp.DualSidePosition.bool(), nil
}

func (b *binanceAdapter) EnsureOneWay(ctx context.Context) error {
	oneWay, err := b.CheckAccountMode(ctx)
	if err != nil {
		return err
	}
	if !oneWay {
		return fmt.Errorf("binance account is in hedge (dual-side) position mode; switch to one-way mode before trading")
	}
	return nil
}

func (b *binanceAdapter) SetLeverage(ctx context.Context, symbol string, lev int) error {
	params := url.Values{}
	params.Set("symbol", strings.ToUpper(strings.TrimSpace(symbol)))
	params.Set("leverage", strconv.Itoa(lev))
	_, _, err := b.do(ctx, http.MethodPost, "/fapi/v1/leverage", params, true)
	return err
}

func (b *binanceAdapter) Balance(ctx context.Context) (decimal.Decimal, error) {
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v2/account", nil, true)
	if err != nil {
		return decimal.Zero, err
	}
	var resp struct {
		TotalMarginBalance flexStr `json:"totalMarginBalance"`
		TotalWalletBalance flexStr `json:"totalWalletBalance"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return decimal.Zero, fmt.Errorf("parse binance account: %w", err)
	}
	if strings.TrimSpace(string(resp.TotalMarginBalance)) != "" {
		return dec(string(resp.TotalMarginBalance)), nil
	}
	return dec(string(resp.TotalWalletBalance)), nil
}

func (b *binanceAdapter) Positions(ctx context.Context) ([]Position, error) {
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v2/positionRisk", nil, true)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Symbol      string  `json:"symbol"`
		PositionAmt flexStr `json:"positionAmt"`
		EntryPrice  flexStr `json:"entryPrice"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parse binance positions: %w", err)
	}
	type agg struct {
		net   decimal.Decimal
		entry decimal.Decimal
	}
	order := make([]string, 0, len(rows))
	bySym := make(map[string]*agg)
	for _, r := range rows {
		amt := dec(string(r.PositionAmt))
		if !amt.IsZero() {
			a, ok := bySym[r.Symbol]
			if !ok {
				a = &agg{}
				bySym[r.Symbol] = a
				order = append(order, r.Symbol)
			}
			a.net = a.net.Add(amt)
		}
		if a, ok := bySym[r.Symbol]; ok && a.entry.IsZero() {
			if e := dec(string(r.EntryPrice)); !e.IsZero() {
				a.entry = e
			}
		}
	}
	out := make([]Position, 0, len(order))
	for _, sym := range order {
		a := bySym[sym]
		if a.net.IsZero() {
			continue
		}
		side := 1
		if a.net.IsNegative() {
			side = -1
		}
		out = append(out, Position{Symbol: sym, Side: side, Qty: absDec(a.net), EntryPrice: a.entry})
	}
	return out, nil
}

type binanceOrder struct {
	Symbol        string    `json:"symbol"`
	OrderID       flexStr   `json:"orderId"`
	ClientOrderID string    `json:"clientOrderId"`
	Side          string    `json:"side"`
	OrigQty       flexStr   `json:"origQty"`
	ExecutedQty   flexStr   `json:"executedQty"`
	AvgPrice      flexStr   `json:"avgPrice"`
	Status        string    `json:"status"`
	ReduceOnly    *flexBool `json:"reduceOnly"`
	UpdateTime    flexStr   `json:"updateTime"`
	Time          flexStr   `json:"time"`
}

func (b *binanceAdapter) mapOrder(o binanceOrder, contractSize decimal.Decimal, fb Order) Order {
	if contractSize.IsZero() {
		contractSize = decimal.NewFromInt(1)
	}
	sym := o.Symbol
	if sym == "" {
		sym = fb.Symbol
	}
	side := strings.ToUpper(o.Side)
	if side == "" {
		side = fb.Side
	}
	cid := b.ids.caller(o.ClientOrderID, "")
	if cid == "" {
		cid = fb.ClientOrderID
	}
	qty := dec(string(o.OrigQty)).Mul(contractSize)
	if !qty.IsPositive() && fb.Qty.IsPositive() {
		qty = fb.Qty
	}
	filled := dec(string(o.ExecutedQty)).Mul(contractSize)
	avg := dec(string(o.AvgPrice))
	status := strings.ToUpper(o.Status)
	if status == "" {
		status = "NEW"
	}
	reduce := fb.ReduceOnly
	if o.ReduceOnly != nil {
		reduce = o.ReduceOnly.bool()
	}
	updated := msTime(o.UpdateTime)
	if updated.IsZero() {
		updated = msTime(o.Time)
	}
	return Order{
		Symbol:          sym,
		ExchangeSym:     sym,
		ClientOrderID:   cid,
		ExchangeOrderID: string(o.OrderID),
		Side:            side,
		Qty:             qty,
		FilledQty:       filled,
		AvgPrice:        avg,
		Status:          status,
		ReduceOnly:      reduce,
		UpdatedAt:       updated,
	}
}

func (b *binanceAdapter) OpenOrders(ctx context.Context) ([]Order, error) {
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/openOrders", nil, true)
	if err != nil {
		return nil, err
	}
	var rows []binanceOrder
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parse binance open orders: %w", err)
	}
	out := make([]Order, 0, len(rows))
	for _, r := range rows {
		out = append(out, b.mapOrder(r, decimal.NewFromInt(1), Order{}))
	}
	return out, nil
}

func (b *binanceAdapter) PlaceOrder(ctx context.Context, req OrderRequest) (Order, error) {
	side, _, err := normalizeSide(req.Side)
	if err != nil {
		return Order{}, err
	}
	inst, err := b.Metadata(ctx, req.Symbol)
	if err != nil {
		return Order{}, err
	}
	orderQty, baseQty, err := convertBaseQty(inst, req.Qty)
	if err != nil {
		return Order{}, err
	}
	wire := b.ids.wire(req.ClientOrderID, "")
	params := url.Values{}
	params.Set("symbol", inst.ExchangeSym)
	params.Set("side", side)
	params.Set("type", "MARKET")
	params.Set("quantity", orderQty.String())
	params.Set("newClientOrderId", wire)
	params.Set("reduceOnly", strconv.FormatBool(req.ReduceOnly))
	_, body, err := b.do(ctx, http.MethodPost, "/fapi/v1/order", params, true)
	if err != nil {
		return Order{}, err
	}
	var o binanceOrder
	if err := json.Unmarshal(body, &o); err != nil {
		return Order{}, fmt.Errorf("parse binance order response: %w", err)
	}
	fb := Order{Symbol: inst.Symbol, ClientOrderID: req.ClientOrderID, Side: side, Qty: baseQty, ReduceOnly: req.ReduceOnly}
	return b.mapOrder(o, inst.ContractSize, fb), nil
}

func (b *binanceAdapter) QueryByClientID(ctx context.Context, symbol, clientOrderID string) (Order, error) {
	wire := b.ids.wire(clientOrderID, "")
	params := url.Values{}
	params.Set("symbol", strings.ToUpper(strings.TrimSpace(symbol)))
	params.Set("origClientOrderId", wire)
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/order", params, true)
	if err != nil {
		return Order{}, err
	}
	var o binanceOrder
	if err := json.Unmarshal(body, &o); err != nil {
		return Order{}, fmt.Errorf("parse binance order: %w", err)
	}
	fb := Order{Symbol: strings.ToUpper(strings.TrimSpace(symbol)), ClientOrderID: clientOrderID}
	return b.mapOrder(o, decimal.NewFromInt(1), fb), nil
}

func (b *binanceAdapter) Cancel(ctx context.Context, symbol, clientOrderID string) error {
	wire := b.ids.wire(clientOrderID, "")
	params := url.Values{}
	params.Set("symbol", strings.ToUpper(strings.TrimSpace(symbol)))
	params.Set("origClientOrderId", wire)
	_, _, err := b.do(ctx, http.MethodDelete, "/fapi/v1/order", params, true)
	return err
}

func (b *binanceAdapter) UserTrades(ctx context.Context, since time.Time) ([]Fill, error) {
	params := url.Values{}
	if !since.IsZero() {
		params.Set("startTime", strconv.FormatInt(since.UnixMilli(), 10))
	}
	params.Set("limit", "1000")
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/userTrades", params, true)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Symbol          string  `json:"symbol"`
		OrderID         flexStr `json:"orderId"`
		ClientOrderID   string  `json:"clientOrderId"`
		Side            string  `json:"side"`
		Price           flexStr `json:"price"`
		Qty             flexStr `json:"qty"`
		Commission      flexStr `json:"commission"`
		CommissionAsset string  `json:"commissionAsset"`
		Time            flexStr `json:"time"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parse binance userTrades: %w", err)
	}
	out := make([]Fill, 0, len(rows))
	for _, r := range rows {
		t := msTime(r.Time)
		if !since.IsZero() && !t.IsZero() && t.Before(since) {
			continue
		}
		out = append(out, Fill{
			Symbol:          r.Symbol,
			ExchangeOrderID: string(r.OrderID),
			ClientOrderID:   b.ids.caller(r.ClientOrderID, ""),
			Side:            strings.ToUpper(r.Side),
			Price:           dec(string(r.Price)),
			Qty:             dec(string(r.Qty)),
			Fee:             dec(string(r.Commission)),
			FeeAsset:        r.CommissionAsset,
			Time:            t,
		})
	}
	return out, nil
}

func (b *binanceAdapter) MarkPrice(ctx context.Context, symbol string) (decimal.Decimal, error) {
	params := url.Values{}
	params.Set("symbol", strings.ToUpper(strings.TrimSpace(symbol)))
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/premiumIndex", params, true)
	if err != nil {
		return decimal.Zero, err
	}
	var resp struct {
		MarkPrice flexStr `json:"markPrice"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return decimal.Zero, fmt.Errorf("parse binance mark price: %w", err)
	}
	return dec(string(resp.MarkPrice)), nil
}
