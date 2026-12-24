package exchange

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newSpotTestAdapter(t *testing.T) (*binanceAdapter, *httptest.Server) {
	t.Helper()
	b := NewBinance(Config{APIKey: "k", APISecret: "s"}).(*binanceAdapter)
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	b.baseURL = ts.URL
	b.spotBaseURL = ts.URL
	return b, ts
}

func spotTestServer(t *testing.T) (*binanceAdapter, *httptest.Server) {
	t.Helper()
	b, ts := newSpotTestAdapter(t)
	mux := ts.Config.Handler.(*http.ServeMux)

	mux.HandleFunc("/api/v3/time", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"serverTime": time.Now().UnixMilli() + 1500})
	})
	mux.HandleFunc("/fapi/v1/time", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"serverTime": time.Now().UnixMilli() + 1500})
	})
	mux.HandleFunc("/api/v3/exchangeInfo", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("symbol") != "BNBUSDT" {
			writeJSON(w, map[string]any{"symbols": []any{}})
			return
		}
		writeJSON(w, map[string]any{"symbols": []any{map[string]any{
			"symbol": "BNBUSDT",
			"filters": []any{
				map[string]any{"filterType": "LOT_SIZE", "minQty": "0.01000000", "stepSize": "0.01000000"},
				map[string]any{"filterType": "PRICE_FILTER", "tickSize": "0.01000000"},
				map[string]any{"filterType": "NOTIONAL", "minNotional": "5.00000000"},
			},
		}}})
	})
	mux.HandleFunc("/api/v3/ticker/bookTicker", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"symbol": "BNBUSDT", "bidPrice": "599.50", "askPrice": "599.62"})
	})
	mux.HandleFunc("/api/v3/account", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, map[string]any{"canTrade": true, "balances": []any{
			map[string]any{"asset": "BNB", "free": "0.5", "locked": "0.0"},
			map[string]any{"asset": "USDT", "free": "12.34", "locked": "0.01"},
			map[string]any{"asset": "ETH", "free": "0.0", "locked": "0.0"},
		}})
	})
	mux.HandleFunc("/fapi/v2/account", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, map[string]any{
			"totalWalletBalance": "1000.00", "totalMarginBalance": "1010.50",
			"availableBalance": "800.25", "totalInitialMargin": "150.00",
			"totalPositionInitialMargin": "140.00", "totalOpenOrderInitialMargin": "10.00",
		})
	})
	mux.HandleFunc("/fapi/v2/balance", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, []any{
			map[string]any{"asset": "USDT", "maxWithdrawAmount": "780.00"},
			map[string]any{"asset": "BNB", "maxWithdrawAmount": "0.4"},
		})
	})
	mux.HandleFunc("/fapi/v1/commissionRate", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, map[string]any{"symbol": r.URL.Query().Get("symbol"), "makerCommissionRate": "0.0002", "takerCommissionRate": "0.0005"})
	})
	mux.HandleFunc("/fapi/v1/feeBurn", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, map[string]any{"feeBurn": false})
	})
	mux.HandleFunc("/sapi/v1/simple-earn/flexible/list", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		if r.URL.Query().Get("asset") != "USDT" {
			writeJSON(w, map[string]any{"total": 0, "rows": []any{}})
			return
		}
		writeJSON(w, map[string]any{"total": 1, "rows": []any{map[string]any{
			"productId": "USDT001", "asset": "USDT", "apr": "1.99000",
			"canPurchase": true, "canRedeem": true,
			"minAmount": "0.00000001", "maxPurchaseLimit": "200000",
		}}})
	})
	mux.HandleFunc("/sapi/v1/simple-earn/flexible/position", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, map[string]any{"total": 1, "rows": []any{map[string]any{
			"productId": "USDT001", "asset": "USDT", "totalAmount": "42.5",
		}}})
	})
	mux.HandleFunc("/sapi/v1/simple-earn/flexible/personalLeftQuota", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, map[string]any{"leftPersonalQuota": "199957.5"})
	})
	mux.HandleFunc("/sapi/v1/asset/transfer", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, map[string]any{"total": 1, "rows": []any{map[string]any{
			"tranId": 13569036417, "asset": "USDT", "amount": "20.0",
			"type": "UMFUTURE_MAIN", "status": "CONFIRMED",
			"transtamp": time.Now().UnixMilli(),
		}}})
	})
	mux.HandleFunc("/api/v3/myTrades", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, []any{map[string]any{
			"id": 7, "orderId": 98, "price": "599.60", "qty": "0.02",
			"commission": "0.000012", "commissionAsset": "BNB",
			"time": time.Now().UnixMilli(),
		}})
	})
	mux.HandleFunc("/fapi/v1/userTrades", func(w http.ResponseWriter, r *http.Request) {
		requireSig(r)
		writeJSON(w, []any{map[string]any{
			"symbol": "BTCUSDT", "orderId": 99, "clientOrderId": "axtest1",
			"side": "BUY", "price": "42000.5", "qty": "0.001",
			"commission": "0.00021", "commissionAsset": "BNB",
			"time": time.Now().UnixMilli(),
		}})
	})
	return b, ts
}

func requireSig(r *http.Request) {
	if r.Header.Get("X-MBX-APIKEY") == "" {
		panic("signed request missing API key header")
	}
	if r.URL.Query().Get("signature") == "" || r.URL.Query().Get("timestamp") == "" {
		panic("signed request missing signature/timestamp")
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestSyncTimeOffset(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	ctx := context.Background()
	tsync, err := b.SyncTime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tsync.FapiRTT <= 0 || tsync.SpotRTT <= 0 {
		t.Fatalf("RTT not measured: %+v", tsync)
	}
	if tsync.FapiOffset < 1000*time.Millisecond || tsync.FapiOffset > 2000*time.Millisecond {
		t.Fatalf("fapi offset %v outside mocked 1500ms window", tsync.FapiOffset)
	}
	if got := b.timeOffset.Load(); got < 1000 || got > 2000 {
		t.Fatalf("stored offset %dms not calibrated", got)
	}
}

func TestFuturesSnapshotFields(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	snap, err := b.FuturesSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.TotalMarginBalance.String() != "1010.5" {
		t.Fatalf("margin balance = %s", snap.TotalMarginBalance)
	}
	if snap.AvailableBalance.String() != "800.25" {
		t.Fatalf("available = %s", snap.AvailableBalance)
	}
	if snap.MaxTransferable.String() != "780" {
		t.Fatalf("max transferable = %s", snap.MaxTransferable)
	}
	if !snap.PositionInitialMargin.Equal(dec("140")) || !snap.OpenOrderInitialMargin.Equal(dec("10")) {
		t.Fatalf("initial margins wrong: %+v", snap)
	}
}

func TestSpotInstrumentAndQuote(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	ctx := context.Background()
	inst, err := b.SpotInstrument(ctx, "BNBUSDT")
	if err != nil {
		t.Fatal(err)
	}
	if inst.MinNotional.String() != "5" || inst.StepSize.String() != "0.01" {
		t.Fatalf("filters = %+v", inst)
	}
	q, err := b.SpotBookTicker(ctx, "BNBUSDT")
	if err != nil {
		t.Fatal(err)
	}
	spread := q.Ask.Sub(q.Bid).Div(q.Bid).Mul(dec("10000"))
	if spread.Round(2).String() != "2" {
		t.Fatalf("spread bps = %s", spread)
	}
}

func TestSpotBalancesSkipZero(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	bal, err := b.SpotBalances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bal) != 2 {
		t.Fatalf("expected BNB+USDT only, got %d rows", len(bal))
	}
}

func TestFlexibleAndQuota(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	ctx := context.Background()
	prods, err := b.FlexibleProducts(ctx, "USDT")
	if err != nil {
		t.Fatal(err)
	}
	if len(prods) != 1 || prods[0].ProductID != "USDT001" || prods[0].APR != "1.99000" {
		t.Fatalf("products = %+v", prods)
	}
	pos, err := b.FlexiblePositions(ctx, "USDT")
	if err != nil {
		t.Fatal(err)
	}
	if len(pos) != 1 || !pos[0].TotalAmount.Equal(dec("42.5")) {
		t.Fatalf("positions = %+v", pos)
	}
	q, err := b.PersonalLeftQuota(ctx, "USDT001")
	if err != nil {
		t.Fatal(err)
	}
	if !q.Equal(dec("199957.5")) {
		t.Fatalf("quota = %s", q)
	}
}

func TestUserTradesFeeAsset(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	fills, err := b.UserTrades(context.Background(), time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(fills) != 1 {
		t.Fatalf("fills = %d", len(fills))
	}
	if fills[0].FeeAsset != "BNB" {
		t.Fatalf("fee asset = %q", fills[0].FeeAsset)
	}
}

func TestTransferHistory(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	recs, err := b.TransferHistory(context.Background(), time.Now().Add(-48*time.Hour), time.Now(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].TranID != 13569036417 || !recs[0].Amount.Equal(dec("20")) {
		t.Fatalf("records = %+v", recs)
	}
	if !strings.EqualFold(recs[0].Status, "CONFIRMED") {
		t.Fatalf("status = %q", recs[0].Status)
	}
}

func TestSpotUserTradesSigned(t *testing.T) {
	b, ts := spotTestServer(t)
	defer ts.Close()
	trades, err := b.SpotUserTrades(context.Background(), "BNBUSDT", time.Time{})
	if err != nil {
		t.Fatalf("spot myTrades: %v", err)
	}
	if len(trades) != 1 || trades[0].CommissionAsset != "BNB" {
		t.Fatalf("spot trades = %+v", trades)
	}
}
