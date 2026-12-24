package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestAppliedStateRoundTrip(t *testing.T) {
	s := openTemp(t)
	if _, ok, _ := s.GetAppliedState("axiom_btc"); ok {
		t.Fatal("fresh store has applied state")
	}
	now := time.Now().UTC().Truncate(time.Second)
	exp := now.Add(24 * time.Hour)
	if err := s.SetAppliedState(AppliedState{StrategyID: "axiom_btc", Seq: 42, BarCloseTime: now, ExpiresAt: &exp, AppliedAt: now}); err != nil {
		t.Fatal(err)
	}
	a, ok, err := s.GetAppliedState("axiom_btc")
	if err != nil || !ok || a.Seq != 42 || !a.BarCloseTime.Equal(now) || a.ExpiresAt == nil || !a.ExpiresAt.Equal(exp) {
		t.Fatalf("roundtrip: %+v ok=%v err=%v", a, ok, err)
	}
}

func TestReopenPersists(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertPosition("axiom_btc", Position{Symbol: "BTCUSDT", Side: 1, Qty: "0.5", EntryPx: "100", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAppliedState(AppliedState{StrategyID: "axiom_btc", Seq: 3, BarCloseTime: now, AppliedAt: now}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	pos, _ := s2.GetPositions("axiom_btc")
	if pos["BTCUSDT"].Side != 1 || pos["BTCUSDT"].Qty != "0.5" {
		t.Fatalf("position lost after reopen: %+v", pos)
	}
	a, ok, _ := s2.GetAppliedState("axiom_btc")
	if !ok || a.Seq != 3 {
		t.Fatalf("applied state lost after reopen: %+v", a)
	}
}

func TestReconcilePositionsFlattensMissing(t *testing.T) {
	s := openTemp(t)
	now := time.Now().UTC()
	if err := s.UpsertPosition("axiom_btc", Position{Symbol: "BTCUSDT", Side: 1, Qty: "1", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertPosition("axiom_btc", Position{Symbol: "ETHUSDT", Side: -1, Qty: "2", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcilePositions("axiom_btc", []Position{{Symbol: "ETHUSDT", Side: -1, Qty: "2", EntryPx: "5", UpdatedAt: now}}, now); err != nil {
		t.Fatal(err)
	}
	pos, _ := s.GetPositions("axiom_btc")
	if pos["BTCUSDT"].Side != 0 || pos["BTCUSDT"].Qty != "0" {
		t.Fatalf("missing symbol not flattened: %+v", pos["BTCUSDT"])
	}
	if pos["ETHUSDT"].Side != -1 {
		t.Fatalf("live symbol clobbered: %+v", pos["ETHUSDT"])
	}
}

func TestIntentUpsertAndTrim(t *testing.T) {
	s := openTemp(t)
	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < maxIntents+20; i++ {
		if err := s.UpsertIntent(OrderIntent{
			StrategyID: "s", ClientOrderID: string(rune('a'+i%26)) + time.Duration(i).String(),
			Symbol: "X", Side: "BUY", Qty: "1", Status: "FILLED",
			CreatedAt: now.Add(time.Duration(i) * time.Second), UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := s.ListIntents("s", 0)
	if len(list) > maxIntents {
		t.Fatalf("intents not trimmed: %d", len(list))
	}
}

func TestOrdersJSONLAppend(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.UpsertIntent(OrderIntent{StrategyID: "s", ClientOrderID: "c1", Symbol: "X", Side: "BUY", Qty: "1", Status: "FILLED", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	b, err := os.ReadFile(filepath.Join(dir, "orders.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var ev map[string]any
	if err := json.Unmarshal(b, &ev); err != nil {
		t.Fatalf("orders.jsonl not valid jsonl: %v", err)
	}
	if ev["kind"] != "order" {
		t.Fatalf("kind=%v", ev["kind"])
	}
}

func TestSignalsLogUpsert(t *testing.T) {
	s := openTemp(t)
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.LogSignal("s", 5, now, now, true, "h"); err != nil {
		t.Fatal(err)
	}
	if err := s.LogSignal("s", 5, now, now, false, "h2"); err != nil {
		t.Fatal(err)
	}
	var verified int
	for _, sig := range s.m.Signals {
		if sig.Seq == 5 {
			verified++
			if sig.Verified {
				t.Fatal("signal log upsert failed to replace")
			}
		}
	}
	if verified != 1 {
		t.Fatalf("duplicate signal entries: %d", verified)
	}
}

func TestTargetsRoundTrip(t *testing.T) {
	s := openTemp(t)
	now := time.Now().UTC()
	targets := []proto.SymbolTarget{{Symbol: "BTCUSDT", TargetPos: 1, Weight: 1}}
	if err := s.SetTargets("s", now, targets); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetTargets("s")
	if len(got) != 1 || got[0].Symbol != "BTCUSDT" || got[0].TargetPos != 1 {
		t.Fatalf("targets: %+v", got)
	}
}
