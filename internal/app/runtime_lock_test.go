package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/config"
)

func mustDec(s string) decimal.Decimal {
	return decimal.RequireFromString(s)
}

func lockTestProfile() *config.Profile {
	return &config.Profile{
		Server:   config.ServerConfig{BaseURL: "http://127.0.0.1:1", Token: "axp_lock-test-0000"},
		Strategy: "axiom_btc",
		Exchange: config.ExchangeConfig{Name: "gate", APIKey: "k", APISecret: "s"},
		Trading: config.TradingConfig{
			Mode: "fixed_notional", FixedNotionalUSDT: mustDec("1000"),
			DryRun: true, PollIntervalSec: 60, MaxLeverage: 1,
		},
	}
}

// TestProfileLockGuardsConcurrentStart: two runtimes on the same profile dir
// cannot run at once; a crashed holder's stale lock clears automatically.
func TestProfileLockGuardsConcurrentStart(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	prof := lockTestProfile()

	rt1, err := New(cfgPath, "btc", prof, nil)
	if err != nil {
		t.Fatalf("runtime1: %v", err)
	}
	defer rt1.Close()
	rt2, err := New(cfgPath, "btc", prof, nil)
	if err != nil {
		t.Fatalf("runtime2: %v", err)
	}
	defer rt2.Close()

	if err := rt1.Start(); err != nil {
		t.Fatalf("start1: %v", err)
	}
	err = rt2.Start()
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("start2 err = %v, want lock conflict", err)
	}
	rt1.Stop()
	if err := rt2.Start(); err != nil {
		t.Fatalf("start2 after stop1: %v", err)
	}

	// A stale lock (crashed holder) must be stealable.
	prevStale := lockStaleAfter
	lockStaleAfter = 50 * time.Millisecond
	t.Cleanup(func() { lockStaleAfter = prevStale })
	rt3, err := New(cfgPath, "btc", prof, nil)
	if err != nil {
		t.Fatalf("runtime3: %v", err)
	}
	defer rt3.Close()
	time.Sleep(60 * time.Millisecond) // let rt2's lock go stale
	if err := rt3.Start(); err != nil {
		t.Fatalf("start3 after stale lock: %v", err)
	}
	rt3.Stop()
	rt2.Stop()
}

// TestProfileLockGuardsFlatten: a manual flatten cannot run while another
// process holds the profile lock.
func TestProfileLockGuardsFlatten(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	prof := lockTestProfile()

	rt1, err := New(cfgPath, "btc", prof, nil)
	if err != nil {
		t.Fatalf("runtime1: %v", err)
	}
	defer rt1.Close()
	rt2, err := New(cfgPath, "btc", prof, nil)
	if err != nil {
		t.Fatalf("runtime2: %v", err)
	}
	defer rt2.Close()

	if err := rt1.Start(); err != nil {
		t.Fatalf("start1: %v", err)
	}
	defer rt1.Stop()
	err = rt2.Flatten(context.Background())
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("flatten err = %v, want lock conflict", err)
	}
}
