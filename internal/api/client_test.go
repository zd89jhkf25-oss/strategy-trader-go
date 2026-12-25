package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
)

func newTestClient(t *testing.T, h http.Handler) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "axp_testtoken", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	c.RetryWait = time.Millisecond
	return c, srv
}

func TestStatePollingSinceSeq304(t *testing.T) {
	state := proto.StateResponse{
		StrategyID: "axiom_btc", StrategyVersion: "v1", Schema: proto.DefaultSchema,
		Seq: 7, BarCloseTime: time.Now().UTC(), IssuedAt: time.Now().UTC(),
		IntervalMin: 30, Symbols: []proto.SymbolTarget{{Symbol: "BTCUSDT", TargetPos: 1, Weight: 1}},
	}
	var calls int
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/open/strategies/axiom_btc/state" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer axp_testtoken" {
			t.Errorf("auth header = %q", got)
		}
		calls++
		if r.URL.Query().Get("since_seq") == "7" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(state)
	})
	c, _ := newTestClient(t, h)
	ctx := context.Background()

	got, err := c.State(ctx, "axiom_btc")
	if err != nil || got.Seq != 7 {
		t.Fatalf("first State: seq=%d err=%v", got.Seq, err)
	}
	got, err = c.State(ctx, "axiom_btc")
	if err != nil || got.Seq != 7 {
		t.Fatalf("second State (304 replay): seq=%d err=%v", got.Seq, err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestErrorCodesAreTyped(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(proto.ErrorResponse{Code: proto.ErrSubscriptionExpired, Message: "expired"})
	})
	c, _ := newTestClient(t, h)
	_, err := c.State(context.Background(), "axiom_btc")
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsCode(err, proto.ErrSubscriptionExpired) {
		t.Fatalf("want subscription_expired, got %+v", err)
	}
	if IsCode(err, proto.ErrRateLimited) {
		t.Fatal("false positive on other code")
	}
}

func TestMeAndStrategies(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/open/strategies":
			json.NewEncoder(w).Encode(map[string]any{"strategies": []proto.StrategyInfo{{ID: "axiom_btc", Name: "BTC", IntervalMin: 30}}})
		case "/v1/open/me":
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(MeInfo{AccountID: 2, StrategyID: "axiom_btc",
				Subscription: proto.SubscriptionInfo{Status: "active", Active: true}})
		default:
			w.WriteHeader(404)
		}
	})
	c, _ := newTestClient(t, h)
	ctx := context.Background()

	list, err := c.Strategies(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "axiom_btc" {
		t.Fatalf("Strategies: %+v err=%v", list, err)
	}
	me, err := c.Me(ctx)
	if err != nil || me.StrategyID != "axiom_btc" || !me.Subscription.Active {
		t.Fatalf("Me: %+v err=%v", me, err)
	}
}

func TestRetriesOnServerError(t *testing.T) {
	var calls int
	okState := proto.StateResponse{StrategyID: "s", Seq: 1, IntervalMin: 30, Symbols: []proto.SymbolTarget{{Symbol: "X", TargetPos: 0}}}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(500)
			return
		}
		json.NewEncoder(w).Encode(okState)
	})
	c, _ := newTestClient(t, h)
	_, err := c.State(context.Background(), "s")
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestInvalidConfigRejected(t *testing.T) {
	if _, err := New("not-a-url", "tok", nil); err == nil {
		t.Fatal("base url without scheme accepted")
	}
	if _, err := New("https://x.example.com", "  ", nil); err == nil {
		t.Fatal("empty token accepted")
	}
}

// TestStateNearExpiryRefetchFull: when the replayed snapshot is near (or
// past) expiry, the client forces one full fetch so a renewed subscription's
// live expires_at is honored even though the seq is unchanged.
func TestStateNearExpiryRefetchFull(t *testing.T) {
	now := time.Now().UTC()
	near := now.Add(20 * time.Minute)
	far := now.Add(48 * time.Hour)
	mk := func(exp time.Time) proto.StateResponse {
		return proto.StateResponse{
			StrategyID: "axiom_btc", StrategyVersion: "v1", Seq: 7,
			BarCloseTime: now, IssuedAt: now, IntervalMin: 30, ExpiresAt: &exp,
			Symbols: []proto.SymbolTarget{{Symbol: "BTCUSDT", TargetPos: 1, Weight: 1}},
		}
	}
	var calls int
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("since_seq") == "7" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		exp := near
		if calls > 1 {
			exp = far // renewal happened server-side
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(mk(exp))
	})
	c, _ := newTestClient(t, h)
	ctx := context.Background()

	if _, err := c.State(ctx, "axiom_btc"); err != nil {
		t.Fatalf("first State: %v", err)
	}
	got, err := c.State(ctx, "axiom_btc")
	if err != nil {
		t.Fatalf("second State: %v", err)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.After(far.Add(-time.Minute)) {
		t.Fatalf("renewed expiry not picked up: %v", got.ExpiresAt)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 (full, 304, refetch)", calls)
	}
}
