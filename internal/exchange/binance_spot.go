// Read-only spot / wallet / Simple Earn / fee endpoints used by the funding
// verification module (docs/资金增强器方案_20261222.md §5). All methods are
// GETs; nothing here can change account state. The write paths (transfer,
// subscribe, redeem, spot buy, feeBurn toggle) are deliberately NOT in this
// file — they are implemented only after explicit user authorization.
package exchange

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const binanceDefaultSpotBaseURL = "https://api.binance.com"

// FundingExchange is the read-only funding surface. Binance-only by design;
// adapters that do not implement it fail a type assertion with a clear error.
type FundingExchange interface {
	// SyncTime samples spot and fapi serverTime and stores the calibration
	// offset used by all subsequent signed requests.
	SyncTime(ctx context.Context) (TimeSync, error)
	FuturesSnapshot(ctx context.Context) (FuturesAccountSnapshot, error)
	SpotBalances(ctx context.Context) ([]SpotBalance, error)
	SpotBookTicker(ctx context.Context, symbol string) (SpotQuote, error)
	SpotInstrument(ctx context.Context, symbol string) (SpotInstrument, error)
	CommissionRate(ctx context.Context, symbol string) (CommissionRate, error)
	FeeBurn(ctx context.Context) (bool, error)
	FlexibleProducts(ctx context.Context, asset string) ([]FlexibleProduct, error)
	FlexiblePositions(ctx context.Context, asset string) ([]FlexiblePosition, error)
	PersonalLeftQuota(ctx context.Context, productID string) (decimal.Decimal, error)
	TransferHistory(ctx context.Context, start, end time.Time, fromAccount, toAccount string) ([]TransferRecord, error)
	SpotUserTrades(ctx context.Context, symbol string, since time.Time) ([]SpotTrade, error)
	UserTrades(ctx context.Context, since time.Time) ([]Fill, error)
}

// TimeSync holds clock calibration samples (server - local), measured with
// the local monotonic clock for RTT.
type TimeSync struct {
	FapiOffset time.Duration
	SpotOffset time.Duration
	FapiRTT    time.Duration
	SpotRTT    time.Duration
}

// FuturesAccountSnapshot separates strategy equity (total margin balance)
// from orderable margin (available) and transferable funds.
type FuturesAccountSnapshot struct {
	TotalWalletBalance     decimal.Decimal
	TotalMarginBalance     decimal.Decimal // strategy equity basis (unrealized incl.)
	AvailableBalance       decimal.Decimal // orderable margin now
	TotalInitialMargin     decimal.Decimal
	PositionInitialMargin  decimal.Decimal
	OpenOrderInitialMargin decimal.Decimal
	MaxTransferable        decimal.Decimal // per-asset withdraw/transfer cap (USDT)
}

// SpotBalance is one spot wallet asset row.
type SpotBalance struct {
	Asset  string
	Free   decimal.Decimal
	Locked decimal.Decimal
}

// SpotQuote is a book ticker snapshot.
type SpotQuote struct {
	Symbol string
	Bid    decimal.Decimal
	Ask    decimal.Decimal
}

// SpotInstrument carries the spot filters needed for BNB purchases.
type SpotInstrument struct {
	Symbol      string
	StepSize    decimal.Decimal
	MinQty      decimal.Decimal
	TickSize    decimal.Decimal
	MinNotional decimal.Decimal
}

// CommissionRate is the account's actual per-symbol futures fee schedule.
type CommissionRate struct {
	Symbol string
	Maker  decimal.Decimal
	Taker  decimal.Decimal
}

// FlexibleProduct is one Simple Earn flexible offering.
type FlexibleProduct struct {
	ProductID   string
	Asset       string
	APR         string // raw string, e.g. "1.23456"
	CanPurchase bool
	CanRedeem   bool
	MinAmount   string
	MaxAmount   string
	LeftQuota   string
	Raw         json.RawMessage
}

// FlexiblePosition is a holding in a flexible product.
type FlexiblePosition struct {
	ProductID   string
	Asset       string
	TotalAmount decimal.Decimal
	Raw         json.RawMessage
}

// TransferRecord is one universal-transfer row.
type TransferRecord struct {
	TranID    int64
	Asset     string
	Amount    decimal.Decimal
	Type      string // e.g. MAIN_UMFUTURE / UMFUTURE_MAIN
	Status    string
	Timestamp time.Time
}

// SpotTrade is one spot execution (used to verify BNB purchase fills).
type SpotTrade struct {
	TradeID         int64
	OrderID         int64
	Price           decimal.Decimal
	Qty             decimal.Decimal
	Commission      decimal.Decimal
	CommissionAsset string
	Time            time.Time
}

// ---------- low-level host routing ----------

// doHost signs and sends against a specific host (spot api / fapi). The fapi
// entry point stays binanceAdapter.do.
func (b *binanceAdapter) doHost(ctx context.Context, host, method, path string, params url.Values, signed bool) (int, []byte, error) {
	q := url.Values{}
	for k, vs := range params {
		q[k] = append([]string(nil), vs...)
	}
	if signed {
		q.Set("recvWindow", binanceRecvWindow)
		q.Set("timestamp", strconv.FormatInt(b.calibratedNowMs(), 10))
	}
	query := q.Encode()
	fullURL := host + path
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
	return status, body, nil
}

func (b *binanceAdapter) spotBase() string {
	if b.spotBaseURL == "" {
		return binanceDefaultSpotBaseURL
	}
	return b.spotBaseURL
}

// calibratedNowMs returns local ms plus the fapi-calibrated offset (0 until
// SyncTime runs). Spot uses its own offset where it matters; keeping one
// shared offset is conservative and simple.
func (b *binanceAdapter) calibratedNowMs() int64 {
	return time.Now().UnixMilli() + b.timeOffset.Load()
}

// ---------- time sync ----------

func (b *binanceAdapter) SyncTime(ctx context.Context) (TimeSync, error) {
	var ts TimeSync
	sample := func(host, path string) (off, rtt time.Duration, err error) {
		t0 := time.Now()
		_, body, err := b.doHost(ctx, host, http.MethodGet, path, nil, false)
		if err != nil {
			return 0, 0, err
		}
		rtt = time.Since(t0)
		var resp struct {
			ServerTime flexStr `json:"serverTime"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return 0, rtt, fmt.Errorf("parse %s time: %w", path, err)
		}
		st, _ := strconv.ParseInt(string(resp.ServerTime), 10, 64)
		if st == 0 {
			return 0, rtt, fmt.Errorf("%s: empty serverTime", path)
		}
		// Offset estimated at the midpoint of the request to remove RTT bias.
		mid := t0.Add(rtt / 2)
		off = time.Duration(st-mid.UnixMilli()) * time.Millisecond
		return off, rtt, nil
	}
	fapiOff, fapiRTT, err := sample(b.baseURL, "/fapi/v1/time")
	if err != nil {
		return ts, fmt.Errorf("fapi time: %w", err)
	}
	spotOff, spotRTT, err := sample(b.spotBase(), "/api/v3/time")
	if err != nil {
		return ts, fmt.Errorf("spot time: %w", err)
	}
	ts = TimeSync{FapiOffset: fapiOff, SpotOffset: spotOff, FapiRTT: fapiRTT, SpotRTT: spotRTT}
	// Store unconditionally: a calibrated timestamp beats local time even
	// when drift is large; the verification report surfaces it to the operator.
	b.timeOffset.Store(fapiOff.Milliseconds())
	return ts, nil
}

// ---------- futures account ----------

func (b *binanceAdapter) FuturesSnapshot(ctx context.Context) (FuturesAccountSnapshot, error) {
	var out FuturesAccountSnapshot
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v2/account", nil, true)
	if err != nil {
		return out, err
	}
	var acc struct {
		TotalWalletBalance     flexStr `json:"totalWalletBalance"`
		TotalMarginBalance     flexStr `json:"totalMarginBalance"`
		AvailableBalance       flexStr `json:"availableBalance"`
		TotalInitialMargin     flexStr `json:"totalInitialMargin"`
		PositionInitialMargin  flexStr `json:"totalPositionInitialMargin"` // documented name
		OpenOrderInitialMargin flexStr `json:"totalOpenOrderInitialMargin"`
	}
	if err := json.Unmarshal(body, &acc); err != nil {
		return out, fmt.Errorf("parse fapi account: %w", err)
	}
	out.TotalWalletBalance = dec(string(acc.TotalWalletBalance))
	out.TotalMarginBalance = dec(string(acc.TotalMarginBalance))
	out.AvailableBalance = dec(string(acc.AvailableBalance))
	out.TotalInitialMargin = dec(string(acc.TotalInitialMargin))
	out.PositionInitialMargin = dec(string(acc.PositionInitialMargin))
	out.OpenOrderInitialMargin = dec(string(acc.OpenOrderInitialMargin))

	// transferable: per-asset maxWithdrawAmount from /fapi/v2/balance
	_, bbody, err := b.do(ctx, http.MethodGet, "/fapi/v2/balance", nil, true)
	if err != nil {
		return out, fmt.Errorf("fapi balance: %w", err)
	}
	var rows []struct {
		Asset       string  `json:"asset"`
		MaxWithdraw flexStr `json:"maxWithdrawAmount"`
	}
	if err := json.Unmarshal(bbody, &rows); err != nil {
		return out, fmt.Errorf("parse fapi balance: %w", err)
	}
	for _, r := range rows {
		if r.Asset == "USDT" {
			out.MaxTransferable = dec(string(r.MaxWithdraw))
			break
		}
	}
	return out, nil
}

// ---------- spot ----------

func (b *binanceAdapter) SpotBalances(ctx context.Context) ([]SpotBalance, error) {
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/api/v3/account", nil, true)
	if err != nil {
		return nil, err
	}
	var acc struct {
		Balances []struct {
			Asset  string  `json:"asset"`
			Free   flexStr `json:"free"`
			Locked flexStr `json:"locked"`
		} `json:"balances"`
	}
	if err := json.Unmarshal(body, &acc); err != nil {
		return nil, fmt.Errorf("parse spot account: %w", err)
	}
	out := make([]SpotBalance, 0, len(acc.Balances))
	for _, r := range acc.Balances {
		free, locked := dec(string(r.Free)), dec(string(r.Locked))
		if free.IsZero() && locked.IsZero() {
			continue
		}
		out = append(out, SpotBalance{Asset: r.Asset, Free: free, Locked: locked})
	}
	return out, nil
}

func (b *binanceAdapter) SpotBookTicker(ctx context.Context, symbol string) (SpotQuote, error) {
	params := url.Values{}
	params.Set("symbol", strings2Upper(symbol))
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/api/v3/ticker/bookTicker", params, false)
	if err != nil {
		return SpotQuote{}, err
	}
	var q struct {
		Symbol   string  `json:"symbol"`
		BidPrice flexStr `json:"bidPrice"`
		AskPrice flexStr `json:"askPrice"`
	}
	if err := json.Unmarshal(body, &q); err != nil {
		return SpotQuote{}, fmt.Errorf("parse bookTicker: %w", err)
	}
	return SpotQuote{Symbol: q.Symbol, Bid: dec(string(q.BidPrice)), Ask: dec(string(q.AskPrice))}, nil
}

func (b *binanceAdapter) SpotInstrument(ctx context.Context, symbol string) (SpotInstrument, error) {
	params := url.Values{}
	params.Set("symbol", strings2Upper(symbol))
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/api/v3/exchangeInfo", params, false)
	if err != nil {
		return SpotInstrument{}, err
	}
	var info struct {
		Symbols []struct {
			Symbol  string `json:"symbol"`
			Status  string `json:"status"`
			Filters []struct {
				FilterType  string  `json:"filterType"`
				StepSize    flexStr `json:"stepSize"`
				MinQty      flexStr `json:"minQty"`
				TickSize    flexStr `json:"tickSize"`
				MinNotional flexStr `json:"minNotional"`
				Notional    flexStr `json:"notional"`
			} `json:"filters"`
		} `json:"symbols"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return SpotInstrument{}, fmt.Errorf("parse spot exchangeInfo: %w", err)
	}
	out := SpotInstrument{Symbol: strings2Upper(symbol)}
	found := false
	for _, s := range info.Symbols {
		if s.Symbol != out.Symbol {
			continue
		}
		found = true
		for _, f := range s.Filters {
			switch f.FilterType {
			case "LOT_SIZE":
				out.StepSize = dec(string(f.StepSize))
				out.MinQty = dec(string(f.MinQty))
			case "PRICE_FILTER":
				out.TickSize = dec(string(f.TickSize))
			case "MIN_NOTIONAL", "NOTIONAL":
				if v := string(f.MinNotional); v != "" {
					out.MinNotional = dec(v)
				} else if v := string(f.Notional); v != "" {
					out.MinNotional = dec(v)
				}
			}
		}
		break
	}
	if !found {
		return out, &APIError{Status: 200, Code: "SYMBOL_NOT_FOUND", Message: "spot symbol " + out.Symbol + " not found", NotFound: true}
	}
	return out, nil
}

func (b *binanceAdapter) SpotUserTrades(ctx context.Context, symbol string, since time.Time) ([]SpotTrade, error) {
	params := url.Values{}
	params.Set("symbol", strings2Upper(symbol))
	if !since.IsZero() {
		params.Set("startTime", strconv.FormatInt(since.UnixMilli(), 10))
	}
	params.Set("limit", "1000")
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/api/v3/myTrades", params, true)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID              int64   `json:"id"`
		OrderID         int64   `json:"orderId"`
		Price           flexStr `json:"price"`
		Qty             flexStr `json:"qty"`
		Commission      flexStr `json:"commission"`
		CommissionAsset string  `json:"commissionAsset"`
		Time            flexStr `json:"time"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("parse spot myTrades: %w", err)
	}
	out := make([]SpotTrade, 0, len(rows))
	for _, r := range rows {
		out = append(out, SpotTrade{
			TradeID: r.ID, OrderID: r.OrderID,
			Price: dec(string(r.Price)), Qty: dec(string(r.Qty)),
			Commission: dec(string(r.Commission)), CommissionAsset: r.CommissionAsset,
			Time: msTime(r.Time),
		})
	}
	return out, nil
}

// ---------- fees ----------

func (b *binanceAdapter) CommissionRate(ctx context.Context, symbol string) (CommissionRate, error) {
	params := url.Values{}
	params.Set("symbol", strings2Upper(symbol))
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/commissionRate", params, true)
	if err != nil {
		return CommissionRate{}, err
	}
	var resp struct {
		Symbol string  `json:"symbol"`
		Maker  flexStr `json:"makerCommissionRate"`
		Taker  flexStr `json:"takerCommissionRate"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return CommissionRate{}, fmt.Errorf("parse commissionRate: %w", err)
	}
	return CommissionRate{Symbol: resp.Symbol, Maker: dec(string(resp.Maker)), Taker: dec(string(resp.Taker))}, nil
}

func (b *binanceAdapter) FeeBurn(ctx context.Context) (bool, error) {
	_, body, err := b.do(ctx, http.MethodGet, "/fapi/v1/feeBurn", nil, true)
	if err != nil {
		return false, err
	}
	var resp struct {
		FeeBurn flexBool `json:"feeBurn"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return false, fmt.Errorf("parse feeBurn: %w", err)
	}
	return resp.FeeBurn.bool(), nil
}

// ---------- simple earn (read) ----------

func (b *binanceAdapter) FlexibleProducts(ctx context.Context, asset string) ([]FlexibleProduct, error) {
	params := url.Values{}
	params.Set("asset", asset)
	params.Set("current", "1")
	params.Set("size", "20")
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/sapi/v1/simple-earn/flexible/list", params, true)
	if err != nil {
		return nil, err
	}
	// envelope {"total":n,"rows":[...]} or bare array
	var env struct {
		Rows []json.RawMessage `json:"rows"`
	}
	var out []FlexibleProduct
	if err := json.Unmarshal(body, &env); err == nil && env.Rows != nil {
		for _, raw := range env.Rows {
			if p, ok := parseFlexibleProduct(raw); ok {
				out = append(out, p)
			}
		}
		return out, nil
	}
	var bare []json.RawMessage
	if err := json.Unmarshal(body, &bare); err != nil {
		return nil, fmt.Errorf("parse flexible list: %w", err)
	}
	for _, raw := range bare {
		if p, ok := parseFlexibleProduct(raw); ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func parseFlexibleProduct(raw json.RawMessage) (FlexibleProduct, bool) {
	var p struct {
		ProductID   string   `json:"productId"`
		Asset       string   `json:"asset"`
		APR         flexStr  `json:"apr"`
		CanPurchase flexBool `json:"canPurchase"`
		CanRedeem   flexBool `json:"canRedeem"`
		MinAmount   flexStr  `json:"minAmount"`
		MaxAmount   flexStr  `json:"maxPurchaseLimit"`
		LeftQuota   flexStr  `json:"leftQuota"` // optional
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ProductID == "" {
		return FlexibleProduct{}, false
	}
	return FlexibleProduct{
		ProductID: p.ProductID, Asset: p.Asset, APR: string(p.APR),
		CanPurchase: p.CanPurchase.bool(), CanRedeem: p.CanRedeem.bool(),
		MinAmount: string(p.MinAmount), MaxAmount: string(p.MaxAmount), LeftQuota: string(p.LeftQuota),
		Raw: append(json.RawMessage(nil), raw...),
	}, true
}

func (b *binanceAdapter) FlexiblePositions(ctx context.Context, asset string) ([]FlexiblePosition, error) {
	params := url.Values{}
	if asset != "" {
		params.Set("asset", asset)
	}
	params.Set("current", "1")
	params.Set("size", "20")
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/sapi/v1/simple-earn/flexible/position", params, true)
	if err != nil {
		return nil, err
	}
	var env struct {
		Rows []json.RawMessage `json:"rows"`
	}
	var out []FlexiblePosition
	if err := json.Unmarshal(body, &env); err != nil || env.Rows == nil {
		return out, nil
	}
	for _, raw := range env.Rows {
		var p struct {
			ProductID   string  `json:"productId"`
			Asset       string  `json:"asset"`
			TotalAmount flexStr `json:"totalAmount"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.ProductID == "" {
			continue
		}
		out = append(out, FlexiblePosition{
			ProductID: p.ProductID, Asset: p.Asset,
			TotalAmount: dec(string(p.TotalAmount)),
			Raw:         append(json.RawMessage(nil), raw...),
		})
	}
	return out, nil
}

func (b *binanceAdapter) PersonalLeftQuota(ctx context.Context, productID string) (decimal.Decimal, error) {
	params := url.Values{}
	params.Set("productId", productID)
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/sapi/v1/simple-earn/flexible/personalLeftQuota", params, true)
	if err != nil {
		return decimal.Zero, err
	}
	var resp struct {
		LeftPersonalQuota flexStr `json:"leftPersonalQuota"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		var n flexStr
		if err2 := json.Unmarshal(body, &n); err2 == nil {
			return dec(string(n)), nil
		}
		return decimal.Zero, fmt.Errorf("parse personalLeftQuota: %w", err)
	}
	return dec(string(resp.LeftPersonalQuota)), nil
}

// ---------- transfer history (read) ----------

func (b *binanceAdapter) TransferHistory(ctx context.Context, start, end time.Time, fromAccount, toAccount string) ([]TransferRecord, error) {
	params := url.Values{}
	if !start.IsZero() {
		params.Set("startTime", strconv.FormatInt(start.UnixMilli(), 10))
	}
	if !end.IsZero() {
		params.Set("endTime", strconv.FormatInt(end.UnixMilli(), 10))
	}
	if fromAccount != "" {
		params.Set("from", fromAccount)
	}
	if toAccount != "" {
		params.Set("to", toAccount)
	}
	params.Set("current", "1")
	params.Set("size", "100")
	_, body, err := b.doHost(ctx, b.spotBase(), http.MethodGet, "/sapi/v1/asset/transfer", params, true)
	if err != nil {
		return nil, err
	}
	var env struct {
		Rows []struct {
			TranID flexStr `json:"tranId"`
			Asset  string  `json:"asset"`
			Amount flexStr `json:"amount"`
			Type   string  `json:"type"`
			Status string  `json:"status"`
			TranTS flexStr `json:"transtamp"`
			Time   flexStr `json:"timestamp"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("parse transfer history: %w", err)
	}
	out := make([]TransferRecord, 0, len(env.Rows))
	for _, r := range env.Rows {
		id, _ := strconv.ParseInt(string(r.TranID), 10, 64)
		ts := msTime(r.TranTS)
		if ts.IsZero() {
			ts = msTime(r.Time)
		}
		out = append(out, TransferRecord{
			TranID: id, Asset: r.Asset, Amount: dec(string(r.Amount)),
			Type: r.Type, Status: r.Status, Timestamp: ts,
		})
	}
	return out, nil
}

func strings2Upper(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

var _ FundingExchange = (*binanceAdapter)(nil)
