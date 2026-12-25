package exchange

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func assertDecEq(t *testing.T, got decimal.Decimal, want string) {
	t.Helper()
	w := decimal.RequireFromString(want)
	if !got.Equal(w) {
		t.Fatalf("decimal mismatch: got %s want %s", got.String(), want)
	}
}

func TestBinanceAdapter(t *testing.T) {
	const (
		key    = "binance-key"
		secret = "binance-secret"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fapi/v1/exchangeInfo":
			_, _ = io.WriteString(w, `{"symbols":[{"symbol":"BTCUSDT","filters":[
				{"filterType":"PRICE_FILTER","tickSize":"0.10"},
				{"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001"},
				{"filterType":"MIN_NOTIONAL","notional":"100"}]}]}`)
		case "/fapi/v1/positionSide/dual":
			verifyBinanceRequest(t, r, key, secret)
			_, _ = io.WriteString(w, `{"dualSidePosition":false}`)
		case "/fapi/v1/leverage":
			verifyBinanceRequest(t, r, key, secret)
			if r.URL.Query().Get("leverage") != "1" {
				t.Errorf("leverage = %q, want 1", r.URL.Query().Get("leverage"))
			}
			_, _ = io.WriteString(w, `{"leverage":1,"symbol":"BTCUSDT"}`)
		case "/fapi/v2/account":
			verifyBinanceRequest(t, r, key, secret)
			_, _ = io.WriteString(w, `{"totalMarginBalance":"1234.56"}`)
		case "/fapi/v2/positionRisk":
			verifyBinanceRequest(t, r, key, secret)
			_, _ = io.WriteString(w, `[
				{"symbol":"BTCUSDT","positionAmt":"0.5","entryPrice":"50000"},
				{"symbol":"ETHUSDT","positionAmt":"-2","entryPrice":"3000"},
				{"symbol":"SOLUSDT","positionAmt":"0","entryPrice":"100"}]`)
		case "/fapi/v1/premiumIndex":
			verifyBinanceRequest(t, r, key, secret)
			_, _ = io.WriteString(w, `{"markPrice":"50000.5"}`)
		case "/fapi/v1/openOrders":
			_, _ = io.WriteString(w, `[]`)
		case "/fapi/v1/order":
			verifyBinanceRequest(t, r, key, secret)
			if r.Method == http.MethodGet {
				if r.URL.Query().Get("origClientOrderId") == "missing" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"code":-2013,"msg":"Order does not exist."}`)
					return
				}
			}
			q := r.URL.Query()
			if q.Get("symbol") != "BTCUSDT" || q.Get("side") != "BUY" || q.Get("type") != "MARKET" ||
				q.Get("newClientOrderId") != "cid123" || q.Get("reduceOnly") != "true" {
				t.Errorf("unexpected order query: %v", q)
			}
			if !decimal.RequireFromString(q.Get("quantity")).Equal(decimal.RequireFromString("0.05")) {
				t.Errorf("quantity = %q, want 0.05", q.Get("quantity"))
			}
			_, _ = io.WriteString(w, `{"symbol":"BTCUSDT","orderId":111,"clientOrderId":"cid123","side":"BUY",
				"origQty":"0.05","executedQty":"0.05","avgPrice":"50000","status":"FILLED",
				"reduceOnly":true,"updateTime":1700000000000}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ad, err := New(Config{Name: "binance", APIKey: key, APISecret: secret, BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if ad.Name() != "binance" {
		t.Fatalf("Name = %q", ad.Name())
	}

	inst, err := ad.Metadata(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if inst.ExchangeSym != "BTCUSDT" || !inst.ContractSize.Equal(decimal.NewFromInt(1)) {
		t.Fatalf("unexpected instrument: %+v", inst)
	}
	assertDecEq(t, inst.StepSize, "0.001")
	assertDecEq(t, inst.MinQty, "0.001")
	assertDecEq(t, inst.MinNotional, "100")
	assertDecEq(t, inst.TickSize, "0.1")
	assertDecEq(t, inst.ToOrderQty(decimal.RequireFromString("0.05")), "0.05")

	oneWay, err := ad.CheckAccountMode(ctx)
	if err != nil || !oneWay {
		t.Fatalf("CheckAccountMode = %v, %v", oneWay, err)
	}
	if err := ad.EnsureOneWay(ctx); err != nil {
		t.Fatalf("EnsureOneWay: %v", err)
	}
	if err := ad.SetLeverage(ctx, "BTCUSDT", 1); err != nil {
		t.Fatalf("SetLeverage: %v", err)
	}

	equity, err := ad.Balance(ctx)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	assertDecEq(t, equity, "1234.56")

	positions, err := ad.Positions(ctx)
	if err != nil {
		t.Fatalf("Positions: %v", err)
	}
	if len(positions) != 2 {
		t.Fatalf("positions len = %d, want 2: %+v", len(positions), positions)
	}
	if positions[0].Symbol != "BTCUSDT" || positions[0].Side != 1 {
		t.Fatalf("unexpected position[0]: %+v", positions[0])
	}
	assertDecEq(t, positions[0].Qty, "0.5")
	assertDecEq(t, positions[0].EntryPrice, "50000")
	if positions[1].Symbol != "ETHUSDT" || positions[1].Side != -1 {
		t.Fatalf("unexpected position[1]: %+v", positions[1])
	}
	assertDecEq(t, positions[1].Qty, "2")

	mark, err := ad.MarkPrice(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("MarkPrice: %v", err)
	}
	assertDecEq(t, mark, "50000.5")

	order, err := ad.PlaceOrder(ctx, OrderRequest{
		Symbol: "BTCUSDT", Side: "BUY", Qty: decimal.RequireFromString("0.05"),
		ClientOrderID: "cid123", ReduceOnly: true,
	})
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if order.ExchangeOrderID != "111" || order.ClientOrderID != "cid123" || order.Side != "BUY" ||
		order.Status != "FILLED" || !order.ReduceOnly {
		t.Fatalf("unexpected order: %+v", order)
	}
	assertDecEq(t, order.Qty, "0.05")
	assertDecEq(t, order.FilledQty, "0.05")
	assertDecEq(t, order.AvgPrice, "50000")

	_, err = ad.QueryByClientID(ctx, "BTCUSDT", "missing")
	if err == nil || !IsNotFound(err) {
		t.Fatalf("QueryByClientID missing err = %v, want IsNotFound", err)
	}

	retryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"code":-1000,"msg":"unavailable"}`)
	}))
	defer retryServer.Close()
	retryAdapter := NewBinance(Config{APIKey: key, APISecret: secret, BaseURL: retryServer.URL})
	if _, err := retryAdapter.Balance(ctx); err == nil || !IsRetryable(err) {
		t.Fatalf("Balance 503 err = %v, want IsRetryable", err)
	}
}

func verifyBinanceRequest(t *testing.T, r *http.Request, key, secret string) {
	t.Helper()
	if got := r.Header.Get("X-MBX-APIKEY"); got != key {
		t.Errorf("X-MBX-APIKEY = %q, want %q", got, key)
	}
	q := r.URL.Query()
	if q.Get("timestamp") == "" || q.Get("recvWindow") != "5000" {
		t.Errorf("missing timestamp/recvWindow: %v", q)
	}
	sig := q.Get("signature")
	if sig == "" {
		t.Errorf("missing signature")
		return
	}
	q.Del("signature")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(q.Encode()))
	want := hex.EncodeToString(mac.Sum(nil))
	if sig != want {
		t.Errorf("binance signature mismatch: got %s want %s", sig, want)
	}
}

func TestGateAdapter(t *testing.T) {
	const (
		key    = "gate-key"
		secret = "gate-secret"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		verifyGateRequest(t, r, body, key, secret)
		switch r.URL.Path {
		case "/futures/usdt/contracts/BTC_USDT":
			_, _ = io.WriteString(w, `{"name":"BTC_USDT","quanto_multiplier":"0.0001","order_size_min":"1","order_size_step":"1","order_price_round":"0.1"}`)
		case "/futures/usdt/accounts":
			_, _ = io.WriteString(w, `{"total":"1000","unrealised_pnl":"-5","in_dual_mode":false}`)
		case "/futures/usdt/positions":
			_, _ = io.WriteString(w, `[{"contract":"BTC_USDT","size":"100","entry_price":"49000","mode":"single"}]`)
		case "/futures/usdt/tickers":
			_, _ = io.WriteString(w, `[{"mark_price":"50000","last":"49999"}]`)
		case "/futures/usdt/orders/t-cid123":
			// Single-order lookup by custom text id.
			_, _ = io.WriteString(w, `{"id":"777","contract":"BTC_USDT","size":"100","left":"0",
				"fill_price":"50000","status":"finished","text":"t-cid123",
				"finish_time":1700000000.5,"reduce_only":true}`)
		case "/futures/usdt/orders/t-missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"label":"ORDER_NOT_FOUND","message":"order not found"}`)
		case "/futures/usdt/orders":
			switch r.Method {
			case http.MethodPost:
				var payload map[string]any
				dec := json.NewDecoder(strings.NewReader(string(body)))
				dec.UseNumber()
				if err := dec.Decode(&payload); err != nil {
					t.Errorf("decode gate order body: %v", err)
				}
				if payload["contract"] != "BTC_USDT" || payload["tif"] != "ioc" || payload["price"] != "0" {
					t.Errorf("unexpected gate order body: %v", payload)
				}
				if payload["text"] != "t-cid123" {
					t.Errorf("text = %v, want t-cid123", payload["text"])
				}
				if payload["reduce_only"] != true {
					t.Errorf("reduce_only = %v, want true", payload["reduce_only"])
				}
				if n, ok := payload["size"].(json.Number); !ok || n.String() != "100" {
					t.Errorf("size = %#v, want 100", payload["size"])
				}
				_, _ = io.WriteString(w, `{"id":"777","contract":"BTC_USDT","size":"100","left":"0",
					"fill_price":"50000","status":"finished","text":"t-cid123",
					"finish_time":1700000000.5,"reduce_only":true}`)
			case http.MethodGet:
				if r.URL.Query().Get("status") != "finished" {
					t.Errorf("finished-list query missing status=finished: %v", r.URL.RawQuery)
				}
				_, _ = io.WriteString(w, `[]`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ad := NewGate(Config{APIKey: key, APISecret: secret, BaseURL: server.URL})
	ctx := context.Background()
	if ad.Name() != "gate" {
		t.Fatalf("Name = %q", ad.Name())
	}

	inst, err := ad.Metadata(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if inst.Symbol != "BTCUSDT" || inst.ExchangeSym != "BTC_USDT" {
		t.Fatalf("unexpected symbols: %+v", inst)
	}
	assertDecEq(t, inst.ContractSize, "0.0001")
	assertDecEq(t, inst.StepSize, "1")
	assertDecEq(t, inst.MinQty, "1")
	assertDecEq(t, inst.TickSize, "0.1")
	assertDecEq(t, inst.ToOrderQty(decimal.RequireFromString("0.01")), "100")
	assertDecEq(t, inst.ToBaseQty(decimal.RequireFromString("100")), "0.01")

	oneWay, err := ad.CheckAccountMode(ctx)
	if err != nil || !oneWay {
		t.Fatalf("CheckAccountMode = %v, %v", oneWay, err)
	}
	if err := ad.EnsureOneWay(ctx); err != nil {
		t.Fatalf("EnsureOneWay: %v", err)
	}

	equity, err := ad.Balance(ctx)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	assertDecEq(t, equity, "995")

	positions, err := ad.Positions(ctx)
	if err != nil {
		t.Fatalf("Positions: %v", err)
	}
	if len(positions) != 1 || positions[0].Symbol != "BTCUSDT" || positions[0].Side != 1 {
		t.Fatalf("unexpected positions: %+v", positions)
	}
	assertDecEq(t, positions[0].Qty, "0.01")
	assertDecEq(t, positions[0].EntryPrice, "49000")

	mark, err := ad.MarkPrice(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("MarkPrice: %v", err)
	}
	assertDecEq(t, mark, "50000")

	order, err := ad.PlaceOrder(ctx, OrderRequest{
		Symbol: "BTCUSDT", Side: "BUY", Qty: decimal.RequireFromString("0.01"),
		ClientOrderID: "cid123", ReduceOnly: true,
	})
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if order.ExchangeOrderID != "777" || order.ClientOrderID != "cid123" || order.Side != "BUY" ||
		order.Status != "FILLED" || !order.ReduceOnly {
		t.Fatalf("unexpected order: %+v", order)
	}
	assertDecEq(t, order.Qty, "0.01")
	assertDecEq(t, order.FilledQty, "0.01")
	assertDecEq(t, order.AvgPrice, "50000")

	_, err = ad.QueryByClientID(ctx, "BTCUSDT", "missing")
	if err == nil || !IsNotFound(err) {
		t.Fatalf("QueryByClientID missing err = %v, want IsNotFound", err)
	}

	found, err := ad.QueryByClientID(ctx, "BTCUSDT", "cid123")
	if err != nil {
		t.Fatalf("QueryByClientID by custom id: %v", err)
	}
	if found.ExchangeOrderID != "777" || found.ClientOrderID != "cid123" ||
		found.Status != "FILLED" || !found.ReduceOnly {
		t.Fatalf("unexpected queried order: %+v", found)
	}
	assertDecEq(t, found.FilledQty, "0.01")
	assertDecEq(t, found.AvgPrice, "50000")

	retryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"label":"REQUEST_LIMIT_EXCEEDED","message":"rate limit"}`)
	}))
	defer retryServer.Close()
	retryAdapter := NewGate(Config{APIKey: key, APISecret: secret, BaseURL: retryServer.URL})
	if _, err := retryAdapter.Balance(ctx); err == nil || !IsRetryable(err) {
		t.Fatalf("Balance 429 err = %v, want IsRetryable", err)
	}
}

func verifyGateRequest(t *testing.T, r *http.Request, body []byte, key, secret string) {
	t.Helper()
	if got := r.Header.Get("KEY"); got != key {
		t.Errorf("KEY = %q, want %q", got, key)
	}
	ts := r.Header.Get("Timestamp")
	if ts == "" {
		t.Errorf("missing Timestamp header")
	}
	bodyHash := sha512.Sum512(body)
	signString := strings.Join([]string{
		strings.ToUpper(r.Method),
		r.URL.Path,
		r.URL.RawQuery,
		hex.EncodeToString(bodyHash[:]),
		ts,
	}, "\n")
	mac := hmac.New(sha512.New, []byte(secret))
	mac.Write([]byte(signString))
	want := hex.EncodeToString(mac.Sum(nil))
	if got := r.Header.Get("SIGN"); got != want {
		t.Errorf("gate SIGN mismatch: got %s want %s (signString=%q)", got, want, signString)
	}
}

func TestOKXAdapter(t *testing.T) {
	const (
		key        = "okx-key"
		secret     = "okx-secret"
		passphrase = "okx-pass"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		verifyOKXRequest(t, r, body, key, secret, passphrase)
		switch r.URL.Path {
		case "/api/v5/public/instruments":
			if r.URL.Query().Get("instId") != "BTC-USDT-SWAP" || r.URL.Query().Get("instType") != "SWAP" {
				t.Errorf("unexpected instruments query: %s", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"instId":"BTC-USDT-SWAP","ctVal":"0.01","ctMult":"1","lotSz":"1","minSz":"1","tickSz":"0.1"}]}`)
		case "/api/v5/public/mark-price":
			_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"markPx":"50000.5"}]}`)
		case "/api/v5/account/config":
			_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"posMode":"net_mode"}]}`)
		case "/api/v5/account/balance":
			_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"totalEq":"2000.5","details":[{"ccy":"USDT","eq":"2000.5"}]}]}`)
		case "/api/v5/account/positions":
			if r.URL.Query().Get("instType") != "SWAP" {
				t.Errorf("positions instType = %q", r.URL.Query().Get("instType"))
			}
			_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"instId":"BTC-USDT-SWAP","pos":"5","posSide":"net","avgPx":"50000"}]}`)
		case "/api/v5/account/set-leverage":
			var payload map[string]string
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Errorf("decode set-leverage body: %v", err)
			}
			if payload["instId"] != "BTC-USDT-SWAP" || payload["lever"] != "1" || payload["mgnMode"] != "cross" {
				t.Errorf("unexpected set-leverage payload: %v", payload)
			}
			_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"instId":"BTC-USDT-SWAP","lever":"1","mgnMode":"cross","sCode":"0","sMsg":""}]}`)
		case "/api/v5/trade/order":
			switch r.Method {
			case http.MethodPost:
				var payload map[string]any
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Errorf("decode okx order body: %v", err)
				}
				if payload["instId"] != "BTC-USDT-SWAP" || payload["tdMode"] != "cross" ||
					payload["side"] != "buy" || payload["ordType"] != "market" ||
					payload["sz"] != "5" || payload["clOrdId"] != "cid123" || payload["reduceOnly"] != true {
					t.Errorf("unexpected okx order payload: %v", payload)
				}
				_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"ordId":"12345","clOrdId":"cid123","sCode":"0","sMsg":"","ts":"1700000000000"}]}`)
			case http.MethodGet:
				if r.URL.Query().Get("clOrdId") == "missing" {
					_, _ = io.WriteString(w, `{"code":"51603","msg":"Order does not exist","data":[]}`)
					return
				}
				_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[]}`)
			case http.MethodDelete:
				_, _ = io.WriteString(w, `{"code":"0","msg":"","data":[{"ordId":"12345","clOrdId":"cid123","sCode":"0","sMsg":""}]}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ad := NewOKX(Config{APIKey: key, APISecret: secret, Passphrase: passphrase, BaseURL: server.URL})
	ctx := context.Background()
	if ad.Name() != "okx" {
		t.Fatalf("Name = %q", ad.Name())
	}

	inst, err := ad.Metadata(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if inst.Symbol != "BTCUSDT" || inst.ExchangeSym != "BTC-USDT-SWAP" {
		t.Fatalf("unexpected symbols: %+v", inst)
	}
	assertDecEq(t, inst.ContractSize, "0.01")
	assertDecEq(t, inst.StepSize, "1")
	assertDecEq(t, inst.MinQty, "1")
	assertDecEq(t, inst.TickSize, "0.1")
	assertDecEq(t, inst.ToOrderQty(decimal.RequireFromString("0.05")), "5")
	assertDecEq(t, inst.ToBaseQty(decimal.RequireFromString("5")), "0.05")

	oneWay, err := ad.CheckAccountMode(ctx)
	if err != nil || !oneWay {
		t.Fatalf("CheckAccountMode = %v, %v", oneWay, err)
	}
	if err := ad.EnsureOneWay(ctx); err != nil {
		t.Fatalf("EnsureOneWay: %v", err)
	}
	if err := ad.SetLeverage(ctx, "BTCUSDT", 1); err != nil {
		t.Fatalf("SetLeverage: %v", err)
	}

	equity, err := ad.Balance(ctx)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	assertDecEq(t, equity, "2000.5")

	positions, err := ad.Positions(ctx)
	if err != nil {
		t.Fatalf("Positions: %v", err)
	}
	if len(positions) != 1 || positions[0].Symbol != "BTCUSDT" || positions[0].Side != 1 {
		t.Fatalf("unexpected positions: %+v", positions)
	}
	assertDecEq(t, positions[0].Qty, "0.05")
	assertDecEq(t, positions[0].EntryPrice, "50000")

	mark, err := ad.MarkPrice(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("MarkPrice: %v", err)
	}
	assertDecEq(t, mark, "50000.5")

	order, err := ad.PlaceOrder(ctx, OrderRequest{
		Symbol: "BTCUSDT", Side: "BUY", Qty: decimal.RequireFromString("0.05"),
		ClientOrderID: "cid123", ReduceOnly: true,
	})
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if order.ExchangeOrderID != "12345" || order.ClientOrderID != "cid123" || order.Side != "BUY" ||
		order.Status != "NEW" || !order.ReduceOnly {
		t.Fatalf("unexpected order: %+v", order)
	}
	assertDecEq(t, order.Qty, "0.05")

	_, err = ad.QueryByClientID(ctx, "BTCUSDT", "missing")
	if err == nil || !IsNotFound(err) {
		t.Fatalf("QueryByClientID missing err = %v, want IsNotFound", err)
	}

	if err := ad.Cancel(ctx, "BTCUSDT", "cid123"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	retryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":"50011","msg":"Rate limit reached","data":[]}`)
	}))
	defer retryServer.Close()
	retryAdapter := NewOKX(Config{APIKey: key, APISecret: secret, Passphrase: passphrase, BaseURL: retryServer.URL})
	if _, err := retryAdapter.Balance(ctx); err == nil || !IsRetryable(err) {
		t.Fatalf("Balance 50011 err = %v, want IsRetryable", err)
	}
}

func verifyOKXRequest(t *testing.T, r *http.Request, body []byte, key, secret, passphrase string) {
	t.Helper()
	if got := r.Header.Get("OK-ACCESS-KEY"); got != key {
		t.Errorf("OK-ACCESS-KEY = %q, want %q", got, key)
	}
	if got := r.Header.Get("OK-ACCESS-PASSPHRASE"); got != passphrase {
		t.Errorf("OK-ACCESS-PASSPHRASE = %q, want %q", got, passphrase)
	}
	ts := r.Header.Get("OK-ACCESS-TIMESTAMP")
	if ts == "" {
		t.Errorf("missing OK-ACCESS-TIMESTAMP")
	}
	prehash := ts + strings.ToUpper(r.Method) + r.URL.RequestURI() + string(body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(prehash))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if got := r.Header.Get("OK-ACCESS-SIGN"); got != want {
		t.Errorf("OK-ACCESS-SIGN mismatch: got %s want %s", got, want)
	}
}
