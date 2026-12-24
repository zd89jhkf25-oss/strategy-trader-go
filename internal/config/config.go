// Package config loads, validates and saves the single YAML config file that
// drives the trader. Secrets stay in this file (0600) on the user's machine
// and are never sent anywhere except the exchange and the strategy service.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/shopspring/decimal"
	"gopkg.in/yaml.v3"
)

type ServerConfig struct {
	BaseURL string `yaml:"base_url"`
	Token   string `yaml:"token"`
}

type ExchangeConfig struct {
	Name       string `yaml:"name"`
	APIKey     string `yaml:"api_key"`
	APISecret  string `yaml:"api_secret"`
	Passphrase string `yaml:"passphrase"`
	BaseURL    string `yaml:"base_url"`
}

type TradingConfig struct {
	Mode                 string          `yaml:"mode"` // equity_weight | fixed_notional
	FixedNotionalUSDT    decimal.Decimal `yaml:"fixed_notional_usdt"`
	FixedQtyBase         decimal.Decimal `yaml:"fixed_qty_base"`
	MaxTotalNotionalUSDT decimal.Decimal `yaml:"max_total_notional_usdt"`
	MaxLeverage          int             `yaml:"max_leverage"`
	DryRun               bool            `yaml:"dry_run"`
	PollIntervalSec      int             `yaml:"poll_interval_sec"`
	OnExpire             string          `yaml:"on_expire"` // flatten | hold
}

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Strategy string         `yaml:"strategy"`
	Exchange ExchangeConfig `yaml:"exchange"`
	Trading  TradingConfig  `yaml:"trading"`
}

// DataDir is where runtime state lives, relative to the config file.
func (c *Config) DataDir() string { return "data" }

func (c *Config) normalize() {
	c.Server.BaseURL = strings.TrimRight(strings.TrimSpace(c.Server.BaseURL), "/")
	c.Server.Token = strings.TrimSpace(c.Server.Token)
	c.Strategy = strings.TrimSpace(c.Strategy)
	c.Exchange.Name = strings.ToLower(strings.TrimSpace(c.Exchange.Name))
	c.Exchange.BaseURL = strings.TrimSpace(c.Exchange.BaseURL)
	c.Trading.Mode = strings.ToLower(strings.TrimSpace(c.Trading.Mode))
	c.Trading.OnExpire = strings.ToLower(strings.TrimSpace(c.Trading.OnExpire))
}

// Validate checks every field the runtime depends on. It returns precise,
// user-facing messages so the setup wizard can point at the exact field.
func (c *Config) Validate() error {
	c.normalize()
	if c.Server.BaseURL == "" {
		return errors.New("server.base_url is required (the address published by the strategy service)")
	}
	if !strings.HasPrefix(c.Server.BaseURL, "https://") && !strings.HasPrefix(c.Server.BaseURL, "http://") {
		return fmt.Errorf("server.base_url must start with https:// (got %q)", c.Server.BaseURL)
	}
	if c.Server.Token == "" {
		return errors.New("server.token is required (generate it on your account page after subscribing)")
	}
	if c.Strategy == "" {
		return errors.New("strategy is required")
	}
	switch c.Exchange.Name {
	case "binance", "gate", "okx":
	default:
		return fmt.Errorf("exchange.name must be binance, gate or okx (got %q)", c.Exchange.Name)
	}
	if c.Exchange.APIKey == "" || c.Exchange.APISecret == "" {
		return errors.New("exchange.api_key and api_secret are required")
	}
	if c.Exchange.Name == "okx" && c.Exchange.Passphrase == "" {
		return errors.New("exchange.passphrase is required for OKX")
	}
	switch c.Trading.Mode {
	case "", "equity_weight":
		c.Trading.Mode = "equity_weight"
	case "fixed_notional":
		if !c.Trading.FixedNotionalUSDT.IsPositive() {
			return errors.New("trading.fixed_notional_usdt must be positive when mode is fixed_notional")
		}
	default:
		return fmt.Errorf("trading.mode must be equity_weight or fixed_notional (got %q)", c.Trading.Mode)
	}
	switch c.Trading.OnExpire {
	case "", "flatten":
		c.Trading.OnExpire = "flatten"
	case "hold":
	default:
		return fmt.Errorf("trading.on_expire must be flatten or hold (got %q)", c.Trading.OnExpire)
	}
	if c.Trading.MaxLeverage == 0 {
		c.Trading.MaxLeverage = 1
	}
	if c.Trading.MaxLeverage != 1 {
		return errors.New("trading.max_leverage must stay 1 (the strategy protocol enforces 1x)")
	}
	if c.Trading.PollIntervalSec <= 0 {
		c.Trading.PollIntervalSec = 60
	}
	return nil
}

// PerSymbolNotionalUSDT returns the fixed per-symbol notional (0 = size by
// equity × weight, the default dynamic mode).
func (c *Config) PerSymbolNotionalUSDT() decimal.Decimal {
	if c.Trading.Mode == "fixed_notional" {
		return c.Trading.FixedNotionalUSDT
	}
	return decimal.Zero
}

// Load reads path; missing file returns a wrapped ErrNotExist so the wizard
// can offer first-run setup.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotExist, path)
		}
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

var ErrNotExist = errors.New("config file not found")

// Save writes the config atomically with 0600 permissions.
func Save(path string, c *Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Example is the commented template written by `init` and shipped as
// config.example.yaml.
const Example = `# strategy-trader-go configuration
# Replace every ⚠️ field, then run: strategy-trader test

server:
  base_url: "https://strategy-api.example.com"   # ⚠️ the address published by the strategy service
  token: "axp_<paste-token-here>"                # ⚠️ generate on your account page after subscribing

strategy: "axiom_btc"                            # ⚠️ the strategy ID you subscribed to

exchange:
  name: "binance"        # binance / okx / gate
  api_key: "..."         # ⚠️ exchange API key — trade permission only, withdrawals disabled
  api_secret: "..."
  passphrase: ""         # OKX only

trading:
  mode: "equity_weight"          # equity_weight (default) | fixed_notional
  fixed_notional_usdt: 0         # only for fixed_notional mode
  fixed_qty_base: 0              # only for daily fixed-quantity strategies
  max_total_notional_usdt: 0     # optional hard cap on total exposure (0 = off)
  max_leverage: 1
  dry_run: true                  # strongly recommended for your first run
  poll_interval_sec: 60
  on_expire: "flatten"           # flatten | hold after the subscription grace period
`

// WriteExample writes the template to path (0600).
func WriteExample(path string) error {
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, []byte(Example), 0o600)
}
