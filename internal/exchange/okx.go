package exchange

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

const okxDefaultBaseURL = "https://www.okx.com"

type okxAdapter struct {
	apiKey     string
	apiSecret  string
	passphrase string
	baseURL    string
	hc         *http.Client

	metaMu sync.RWMutex
	meta   map[string]Instrument
	ids    *clientIDMapper
}

func NewOKX(cfg Config) Exchange {
	return &okxAdapter{
		apiKey:     cfg.APIKey,
		apiSecret:  cfg.APISecret,
		passphrase: cfg.Passphrase,
		baseURL:    normalizeBaseURL(cfg.BaseURL, okxDefaultBaseURL),
		hc:         ensureHTTPClient(cfg.HTTPClient),
		meta:       make(map[string]Instrument),
		ids:        newClientIDMapper(),
	}
}

func (o *okxAdapter) Name() string { return "okx" }

func okxSymbol(symbol string) string {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	if s == "" || strings.HasSuffix(s, "-SWAP") {
		return s
	}
	if strings.HasSuffix(s, "-USDT") {
		return s + "-SWAP"
	}
	if strings.Contains(s, "-") {
		return s
	}
	if strings.HasSuffix(s, "USDT") {
		return strings.TrimSuffix(s, "USDT") + "-USDT-SWAP"
	}
	return s
}

func reverseOKXSymbol(instID string) string {
	s := strings.ToUpper(strings.TrimSpace(instID))
	s = strings.TrimSuffix(s, "-SWAP")
	return strings.ReplaceAll(s, "-", "")
}

func (o *okxAdapter) sign(method, requestPath, body, timestamp string) string {
	prehash := timestamp + strings.ToUpper(method) + requestPath + body
	mac := hmac.New(sha256.New, []byte(o.apiSecret))
	mac.Write([]byte(prehash))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

type okxWrapper struct {
	Code string          `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (o *okxAdapter) do(ctx context.Context, method, path string, query url.Values, body []byte) (int, json.RawMessage, error) {
	queryStr := ""
	if query != nil {
		queryStr = query.Encode()
	}
	requestPath := path
	if queryStr != "" {
		requestPath += "?" + queryStr
	}
	fullURL := o.baseURL + requestPath
	timestamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	signature := o.sign(method, requestPath, string(body), timestamp)

	var req *http.Request
	var err error
	if body != nil {
		req, err = http.NewRequestWithContext(ctx, method, fullURL, strings.NewReader(string(body)))
	} else {
		req, err = http.NewRequestWithContext(ctx, method, fullURL, nil)
	}
	if err != nil {
		return 0, nil, &APIError{Code: "REQUEST", Message: err.Error()}
	}
	req.Header.Set("OK-ACCESS-KEY", o.apiKey)
	req.Header.Set("OK-ACCESS-SIGN", signature)
	req.Header.Set("OK-ACCESS-TIMESTAMP", timestamp)
	req.Header.Set("OK-ACCESS-PASSPHRASE", o.passphrase)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	status, respBody, err := executeRequest(ctx, o.hc, req)
	if err != nil {
		return status, nil, err
	}

	var w okxWrapper
	if unmarshalErr := json.Unmarshal(respBody, &w); unmarshalErr != nil {
		if status >= 400 {
			return status, nil, &APIError{
				Status:    status,
				Code:      strconv.Itoa(status),
				Message:   strings.TrimSpace(string(respBody)),
				Retryable: isRetryableStatus(status),
				NotFound:  status == http.StatusNotFound,
			}
		}
		// Tolerate bare JSON payloads in addition to the standard wrapper.
		return status, json.RawMessage(respBody), nil
	}
	if w.Code != "" && w.Code != "0" {
		return status, nil, okxAPIError(status, w.Code, w.Msg, w.Data)
	}
	if status >= 400 {
		return status, nil, &APIError{
			Status:    status,
			Code:      "HTTP",
			Message:   strings.TrimSpace(string(respBody)),
			Retryable: isRetryableStatus(status),
			NotFound:  status == http.StatusNotFound,
		}
	}
	return status, w.Data, nil
}

func isOKXRetryableCode(code string) bool {
	switch code {
	case "50004", "50011", "50026", "50061":
		return true
	}
	return false
}

func isOKXNotFoundCode(code string) bool {
	switch code {
	case "51603", "51400":
		return true
	}
	return false
}

func okxDetail(data json.RawMessage) (code, msg string) {
	var items []struct {
		SCode flexStr `json:"sCode"`
		SMsg  string  `json:"sMsg"`
	}
	if len(data) == 0 || json.Unmarshal(data, &items) != nil || len(items) == 0 {
		return "", ""
	}
	return string(items[0].SCode), items[0].SMsg
}

func okxAPIError(status int, code, msg string, data json.RawMessage) *APIError {
	dCode, dMsg := okxDetail(data)
	if code == "" || code == "0" {
		code = dCode
	}
	if dMsg != "" {
		if msg != "" {
			msg = msg + " | " + dCode + ": " + dMsg
		} else {
			msg = dCode + ": " + dMsg
		}
	}
	notFound := isOKXNotFoundCode(code) || isOKXNotFoundCode(dCode) || status == http.StatusNotFound
	retryable := isRetryableStatus(status) || isOKXRetryableCode(code) || isOKXRetryableCode(dCode)
	return &APIError{Status: status, Code: code, Message: msg, Retryable: retryable, NotFound: notFound}
}

func checkOKXItemError(status int, data json.RawMessage) error {
	var items []struct {
		SCode flexStr `json:"sCode"`
		SMsg  string  `json:"sMsg"`
	}
	if len(data) == 0 || json.Unmarshal(data, &items) != nil {
		return nil
	}
	for _, it := range items {
		c := string(it.SCode)
		if c != "" && c != "0" {
			return okxAPIError(status, c, it.SMsg, nil)
		}
	}
	return nil
}

func (o *okxAdapter) Metadata(ctx context.Context, symbol string) (Instrument, error) {
	instID := okxSymbol(symbol)
	o.metaMu.RLock()
	if inst, ok := o.meta[instID]; ok {
		o.metaMu.RUnlock()
		return inst, nil
	}
	o.metaMu.RUnlock()

	query := url.Values{}
	query.Set("instType", "SWAP")
	query.Set("instId", instID)
	_, data, err := o.do(ctx, http.MethodGet, "/api/v5/public/instruments", query, nil)
	if err != nil {
		return Instrument{}, err
	}
	var rows []struct {
		InstID string  `json:"instId"`
		CtVal  flexStr `json:"ctVal"`
		CtMult flexStr `json:"ctMult"`
		LotSz  flexStr `json:"lotSz"`
		MinSz  flexStr `json:"minSz"`
		TickSz flexStr `json:"tickSz"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return Instrument{}, fmt.Errorf("parse okx instruments: %w", err)
	}
	if len(rows) == 0 {
		return Instrument{}, &APIError{Status: 200, Code: "INSTRUMENT_NOT_FOUND", Message: fmt.Sprintf("okx instrument %s not found", instID), NotFound: true}
	}
	r := rows[0]
	ctVal := dec(string(r.CtVal))
	ctMult := dec(string(r.CtMult))
	if !ctMult.IsPositive() {
		ctMult = decimal.NewFromInt(1)
	}
	contractSize := ctVal.Mul(ctMult)
	if !contractSize.IsPositive() {
		return Instrument{}, fmt.Errorf("okx instrument %s has invalid ctVal %q", instID, string(r.CtVal))
	}
	step := dec(string(r.LotSz))
	if !step.IsPositive() {
		step = decimal.NewFromInt(1)
	}
	minQty := dec(string(r.MinSz))
	if !minQty.IsPositive() {
		minQty = step
	}
	exchSym := strings.TrimSpace(r.InstID)
	if exchSym == "" {
		exchSym = instID
	}
	inst := Instrument{
		Symbol:       reverseOKXSymbol(exchSym),
		ExchangeSym:  exchSym,
		StepSize:     step,
		MinQty:       minQty,
		MinNotional:  decimal.Zero,
		TickSize:     dec(string(r.TickSz)),
		ContractSize: contractSize,
	}
	o.metaMu.Lock()
	o.meta[instID] = inst
	o.metaMu.Unlock()
	return inst, nil
}

func (o *okxAdapter) CheckAccountMode(ctx context.Context) (bool, error) {
	_, data, err := o.do(ctx, http.MethodGet, "/api/v5/account/config", nil, nil)
	if err != nil {
		return false, err
	}
	var rows []struct {
		PosMode flexStr `json:"posMode"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return false, fmt.Errorf("parse okx account config: %w", err)
	}
	if len(rows) == 0 {
		return false, fmt.Errorf("okx account config returned empty data")
	}
	return strings.EqualFold(string(rows[0].PosMode), "net_mode"), nil
}

func (o *okxAdapter) EnsureOneWay(ctx context.Context) error {
	oneWay, err := o.CheckAccountMode(ctx)
	if err != nil {
		return err
	}
	if !oneWay {
		return fmt.Errorf("okx account is in long_short_mode (hedge/dual) position mode; switch to net_mode (one-way) before trading")
	}
	return nil
}

func (o *okxAdapter) SetLeverage(ctx context.Context, symbol string, lev int) error {
	payload := map[string]string{
		"instId":  okxSymbol(symbol),
		"lever":   strconv.Itoa(lev),
		"mgnMode": "cross",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal okx set leverage: %w", err)
	}
	status, data, err := o.do(ctx, http.MethodPost, "/api/v5/account/set-leverage", nil, raw)
	if err != nil {
		return err
	}
	return checkOKXItemError(status, data)
}

func (o *okxAdapter) Balance(ctx context.Context) (decimal.Decimal, error) {
	_, data, err := o.do(ctx, http.MethodGet, "/api/v5/account/balance", nil, nil)
	if err != nil {
		return decimal.Zero, err
	}
	var rows []struct {
		Details []struct {
			Ccy string  `json:"ccy"`
			Eq  flexStr `json:"eq"`
		} `json:"details"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return decimal.Zero, fmt.Errorf("parse okx balance: %w", err)
	}
	if len(rows) == 0 {
		return decimal.Zero, nil
	}
	// Sizing depends on the USDT equity of this futures account specifically,
	// so a missing row is an error instead of a cross-asset totalEq fallback.
	for _, d := range rows[0].Details {
		if strings.EqualFold(d.Ccy, "USDT") && strings.TrimSpace(string(d.Eq)) != "" {
			return dec(string(d.Eq)), nil
		}
	}
	return decimal.Zero, fmt.Errorf("okx account has no USDT equity row; deposit USDT or check the account mode")
}

func (o *okxAdapter) Positions(ctx context.Context) ([]Position, error) {
	query := url.Values{}
	query.Set("instType", "SWAP")
	_, data, err := o.do(ctx, http.MethodGet, "/api/v5/account/positions", query, nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		InstID    string  `json:"instId"`
		Pos       flexStr `json:"pos"`
		PosSide   string  `json:"posSide"`
		AvgPx     flexStr `json:"avgPx"`
		EntryPx   flexStr `json:"entryPx"`
		OpenAvgPx flexStr `json:"openAvgPx"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("parse okx positions: %w", err)
	}
	instByInst := make(map[string]Instrument)
	out := make([]Position, 0, len(rows))
	for _, r := range rows {
		pos := dec(string(r.Pos))
		if pos.IsZero() {
			continue
		}
		inst, ok := instByInst[r.InstID]
		if !ok {
			inst, err = o.Metadata(ctx, reverseOKXSymbol(r.InstID))
			if err != nil {
				return nil, err
			}
			instByInst[r.InstID] = inst
		}
		side := 1
		switch strings.ToLower(r.PosSide) {
		case "long":
			side = 1
		case "short":
			side = -1
		default:
			if pos.IsNegative() {
				side = -1
			}
		}
		entry := dec(string(r.AvgPx))
		if entry.IsZero() {
			entry = dec(string(r.EntryPx))
		}
		if entry.IsZero() {
			entry = dec(string(r.OpenAvgPx))
		}
		out = append(out, Position{
			Symbol:     reverseOKXSymbol(r.InstID),
			Side:       side,
			Qty:        absDec(pos).Mul(inst.ContractSize),
			EntryPrice: entry,
		})
	}
	return out, nil
}

type okxOrder struct {
	InstID     flexStr   `json:"instId"`
	OrdID      flexStr   `json:"ordId"`
	ClOrdID    flexStr   `json:"clOrdId"`
	Side       flexStr   `json:"side"`
	Sz         flexStr   `json:"sz"`
	AccFillSz  flexStr   `json:"accFillSz"`
	Px         flexStr   `json:"px"`
	AvgPx      flexStr   `json:"avgPx"`
	State      flexStr   `json:"state"`
	ReduceOnly *flexBool `json:"reduceOnly"`
	CTime      flexStr   `json:"cTime"`
	UTime      flexStr   `json:"uTime"`
}

func mapOKXState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "live":
		return "NEW"
	case "partially_filled":
		return "PARTIALLY_FILLED"
	case "filled":
		return "FILLED"
	case "canceled", "mmp_canceled":
		return "CANCELED"
	case "failed":
		return "REJECTED"
	case "":
		return "NEW"
	default:
		return strings.ToUpper(state)
	}
}

func (o *okxAdapter) mapOrder(ord okxOrder, contractSize decimal.Decimal, fb Order) Order {
	if contractSize.IsZero() {
		contractSize = decimal.NewFromInt(1)
	}
	exchSym := string(ord.InstID)
	if exchSym == "" {
		exchSym = fb.ExchangeSym
	}
	sym := fb.Symbol
	if sym == "" && exchSym != "" {
		sym = reverseOKXSymbol(exchSym)
	}
	side := strings.ToUpper(string(ord.Side))
	if side == "" {
		side = fb.Side
	}
	cid := o.ids.caller(string(ord.ClOrdID), "")
	if cid == "" {
		cid = fb.ClientOrderID
	}
	qty := dec(string(ord.Sz)).Mul(contractSize)
	if !qty.IsPositive() && fb.Qty.IsPositive() {
		qty = fb.Qty
	}
	reduce := fb.ReduceOnly
	if ord.ReduceOnly != nil {
		reduce = ord.ReduceOnly.bool()
	}
	updated := msTime(ord.UTime)
	if updated.IsZero() {
		updated = msTime(ord.CTime)
	}
	return Order{
		Symbol:          sym,
		ExchangeSym:     exchSym,
		ClientOrderID:   cid,
		ExchangeOrderID: string(ord.OrdID),
		Side:            side,
		Qty:             qty,
		FilledQty:       dec(string(ord.AccFillSz)).Mul(contractSize),
		AvgPrice:        dec(string(ord.AvgPx)),
		Status:          mapOKXState(string(ord.State)),
		ReduceOnly:      reduce,
		UpdatedAt:       updated,
	}
}

func (o *okxAdapter) OpenOrders(ctx context.Context) ([]Order, error) {
	query := url.Values{}
	query.Set("instType", "SWAP")
	_, data, err := o.do(ctx, http.MethodGet, "/api/v5/trade/orders-pending", query, nil)
	if err != nil {
		return nil, err
	}
	var rows []okxOrder
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("parse okx pending orders: %w", err)
	}
	instByInst := make(map[string]Instrument)
	out := make([]Order, 0, len(rows))
	for _, r := range rows {
		sym := reverseOKXSymbol(string(r.InstID))
		inst, ok := instByInst[string(r.InstID)]
		if !ok {
			inst, err = o.Metadata(ctx, sym)
			if err != nil {
				return nil, err
			}
			instByInst[string(r.InstID)] = inst
		}
		out = append(out, o.mapOrder(r, inst.ContractSize, Order{Symbol: sym, ExchangeSym: string(r.InstID)}))
	}
	return out, nil
}

func (o *okxAdapter) PlaceOrder(ctx context.Context, req OrderRequest) (Order, error) {
	side, sideLower, err := normalizeSide(req.Side)
	if err != nil {
		return Order{}, err
	}
	inst, err := o.Metadata(ctx, req.Symbol)
	if err != nil {
		return Order{}, err
	}
	orderQty, baseQty, err := convertBaseQty(inst, req.Qty)
	if err != nil {
		return Order{}, err
	}
	wire := o.ids.wire(req.ClientOrderID, "")
	payload := map[string]any{
		"instId":     inst.ExchangeSym,
		"tdMode":     "cross",
		"side":       sideLower,
		"ordType":    "market",
		"sz":         orderQty.String(),
		"clOrdId":    wire,
		"reduceOnly": req.ReduceOnly,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Order{}, fmt.Errorf("marshal okx order: %w", err)
	}
	status, data, err := o.do(ctx, http.MethodPost, "/api/v5/trade/order", nil, raw)
	if err != nil {
		return Order{}, err
	}
	if err := checkOKXItemError(status, data); err != nil {
		return Order{}, err
	}
	var rows []struct {
		OrdID      flexStr   `json:"ordId"`
		ClOrdID    flexStr   `json:"clOrdId"`
		Sz         flexStr   `json:"sz"`
		AccFillSz  flexStr   `json:"accFillSz"`
		AvgPx      flexStr   `json:"avgPx"`
		State      flexStr   `json:"state"`
		ReduceOnly *flexBool `json:"reduceOnly"`
		Ts         flexStr   `json:"ts"`
		UTime      flexStr   `json:"uTime"`
		CTime      flexStr   `json:"cTime"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return Order{}, fmt.Errorf("parse okx order response: %w", err)
	}
	if len(rows) == 0 || string(rows[0].OrdID) == "" {
		return Order{}, fmt.Errorf("okx order response missing ordId")
	}
	r := rows[0]
	uTime := r.UTime
	if strings.TrimSpace(string(uTime)) == "" {
		uTime = r.Ts
	}
	ord := okxOrder{
		InstID:     flexStr(inst.ExchangeSym),
		OrdID:      r.OrdID,
		ClOrdID:    r.ClOrdID,
		Side:       flexStr(sideLower),
		Sz:         r.Sz,
		AccFillSz:  r.AccFillSz,
		AvgPx:      r.AvgPx,
		State:      r.State,
		ReduceOnly: r.ReduceOnly,
		CTime:      r.CTime,
		UTime:      uTime,
	}
	fb := Order{
		Symbol:        inst.Symbol,
		ExchangeSym:   inst.ExchangeSym,
		ClientOrderID: req.ClientOrderID,
		Side:          side,
		Qty:           baseQty,
		ReduceOnly:    req.ReduceOnly,
	}
	return o.mapOrder(ord, inst.ContractSize, fb), nil
}

func (o *okxAdapter) QueryByClientID(ctx context.Context, symbol, clientOrderID string) (Order, error) {
	instID := okxSymbol(symbol)
	wire := o.ids.wire(clientOrderID, "")
	query := url.Values{}
	query.Set("instId", instID)
	query.Set("clOrdId", wire)
	status, data, err := o.do(ctx, http.MethodGet, "/api/v5/trade/order", query, nil)
	if err != nil {
		return Order{}, err
	}
	var rows []okxOrder
	if err := json.Unmarshal(data, &rows); err != nil {
		return Order{}, fmt.Errorf("parse okx order: %w", err)
	}
	if len(rows) == 0 {
		return Order{}, apiErrorWithNotFound(status, "51603", "okx order not found")
	}
	row := rows[0]
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" {
		sym = reverseOKXSymbol(string(row.InstID))
	}
	inst, err := o.Metadata(ctx, sym)
	if err != nil {
		return Order{}, err
	}
	fb := Order{
		Symbol:        inst.Symbol,
		ExchangeSym:   inst.ExchangeSym,
		ClientOrderID: clientOrderID,
	}
	return o.mapOrder(row, inst.ContractSize, fb), nil
}

func (o *okxAdapter) Cancel(ctx context.Context, symbol, clientOrderID string) error {
	query := url.Values{}
	query.Set("instId", okxSymbol(symbol))
	query.Set("clOrdId", o.ids.wire(clientOrderID, ""))
	status, data, err := o.do(ctx, http.MethodDelete, "/api/v5/trade/order", query, nil)
	if err != nil {
		return err
	}
	return checkOKXItemError(status, data)
}

func (o *okxAdapter) UserTrades(ctx context.Context, since time.Time) ([]Fill, error) {
	query := url.Values{}
	query.Set("instType", "SWAP")
	query.Set("limit", "100")
	if !since.IsZero() {
		query.Set("begin", strconv.FormatInt(since.UnixMilli(), 10))
	}
	_, data, err := o.do(ctx, http.MethodGet, "/api/v5/trade/fills-history", query, nil)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && (ae.NotFound || ae.Status == http.StatusNotFound) {
			fallback := url.Values{}
			fallback.Set("instType", "SWAP")
			fallback.Set("limit", "100")
			_, data, err = o.do(ctx, http.MethodGet, "/api/v5/trade/fills", fallback, nil)
		}
		if err != nil {
			return nil, err
		}
	}
	var rows []struct {
		InstID   string  `json:"instId"`
		OrdID    flexStr `json:"ordId"`
		ClOrdID  flexStr `json:"clOrdId"`
		Side     flexStr `json:"side"`
		FillPx   flexStr `json:"fillPx"`
		FillSz   flexStr `json:"fillSz"`
		Fee      flexStr `json:"fee"`
		Ts       flexStr `json:"ts"`
		FillTime flexStr `json:"fillTime"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("parse okx fills: %w", err)
	}
	instByInst := make(map[string]Instrument)
	out := make([]Fill, 0, len(rows))
	for _, r := range rows {
		t := msTime(r.FillTime)
		if t.IsZero() {
			t = msTime(r.Ts)
		}
		if !since.IsZero() && !t.IsZero() && t.Before(since) {
			continue
		}
		inst, ok := instByInst[r.InstID]
		if !ok {
			inst, err = o.Metadata(ctx, reverseOKXSymbol(r.InstID))
			if err != nil {
				return nil, err
			}
			instByInst[r.InstID] = inst
		}
		out = append(out, Fill{
			Symbol:          reverseOKXSymbol(r.InstID),
			ExchangeOrderID: string(r.OrdID),
			ClientOrderID:   o.ids.caller(string(r.ClOrdID), ""),
			Side:            strings.ToUpper(string(r.Side)),
			Price:           dec(string(r.FillPx)),
			Qty:             dec(string(r.FillSz)).Mul(inst.ContractSize),
			Fee:             dec(string(r.Fee)),
			Time:            t,
		})
	}
	return out, nil
}

func (o *okxAdapter) MarkPrice(ctx context.Context, symbol string) (decimal.Decimal, error) {
	query := url.Values{}
	query.Set("instId", okxSymbol(symbol))
	_, data, err := o.do(ctx, http.MethodGet, "/api/v5/public/mark-price", query, nil)
	if err != nil {
		return decimal.Zero, err
	}
	var rows []struct {
		MarkPx flexStr `json:"markPx"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return decimal.Zero, fmt.Errorf("parse okx mark price: %w", err)
	}
	if len(rows) == 0 {
		return decimal.Zero, fmt.Errorf("okx mark price for %s not found", symbol)
	}
	return dec(string(rows[0].MarkPx)), nil
}
