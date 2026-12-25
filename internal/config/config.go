// Package config loads, validates and saves the single YAML config file that
// drives the trader. One file holds N profiles; each profile is one strategy
// instance with its own token, exchange credentials and trading settings.
// Secrets stay in this file (0600) on the user's machine and are never sent
// anywhere except the exchange and the strategy service.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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

// Profile is one strategy instance: token, strategy, exchange and trading
// settings are all per-profile.
type Profile struct {
	Server   ServerConfig   `yaml:"server"`
	Strategy string         `yaml:"strategy"`
	Exchange ExchangeConfig `yaml:"exchange"`
	Trading  TradingConfig  `yaml:"trading"`
}

// Config is the whole config file.
type Config struct {
	DefaultProfile string              `yaml:"default_profile"`
	Profiles       map[string]*Profile `yaml:"profiles"`
}

// DataDir is where runtime state lives, relative to the config file. Each
// profile gets its own subdirectory.
func (c *Config) DataDir() string { return "data" }

var profileNameRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// ValidProfileName reports whether name is a legal profile key.
func ValidProfileName(name string) bool { return profileNameRe.MatchString(name) }

func (p *Profile) normalize() {
	p.Server.BaseURL = strings.TrimRight(strings.TrimSpace(p.Server.BaseURL), "/")
	p.Server.Token = strings.TrimSpace(p.Server.Token)
	p.Strategy = strings.TrimSpace(p.Strategy)
	p.Exchange.Name = strings.ToLower(strings.TrimSpace(p.Exchange.Name))
	p.Exchange.BaseURL = strings.TrimSpace(p.Exchange.BaseURL)
	p.Trading.Mode = strings.ToLower(strings.TrimSpace(p.Trading.Mode))
	p.Trading.OnExpire = strings.ToLower(strings.TrimSpace(p.Trading.OnExpire))
}

// Validate checks every field the runtime depends on. It returns precise,
// user-facing messages so the setup wizard can point at the exact field.
func (p *Profile) Validate() error {
	p.normalize()
	if p.Server.BaseURL == "" {
		return errors.New("server.base_url is required (the address published by the strategy service)")
	}
	if !strings.HasPrefix(p.Server.BaseURL, "https://") && !strings.HasPrefix(p.Server.BaseURL, "http://") {
		return fmt.Errorf("server.base_url must start with https:// (got %q)", p.Server.BaseURL)
	}
	if p.Server.Token == "" {
		return errors.New("server.token is required (generate it on your account page after subscribing)")
	}
	if p.Strategy == "" {
		return errors.New("strategy is required")
	}
	switch p.Exchange.Name {
	case "binance", "gate", "okx":
	default:
		return fmt.Errorf("exchange.name must be binance, gate or okx (got %q)", p.Exchange.Name)
	}
	if p.Exchange.APIKey == "" || p.Exchange.APISecret == "" {
		return errors.New("exchange.api_key and api_secret are required")
	}
	if p.Exchange.Name == "okx" && p.Exchange.Passphrase == "" {
		return errors.New("exchange.passphrase is required for OKX")
	}
	switch p.Trading.Mode {
	case "", "equity_weight":
		p.Trading.Mode = "equity_weight"
	case "fixed_notional":
		if !p.Trading.FixedNotionalUSDT.IsPositive() {
			return errors.New("trading.fixed_notional_usdt must be positive when mode is fixed_notional")
		}
	default:
		return fmt.Errorf("trading.mode must be equity_weight or fixed_notional (got %q)", p.Trading.Mode)
	}
	switch p.Trading.OnExpire {
	case "", "flatten":
		p.Trading.OnExpire = "flatten"
	case "hold":
	default:
		return fmt.Errorf("trading.on_expire must be flatten or hold (got %q)", p.Trading.OnExpire)
	}
	if p.Trading.MaxLeverage == 0 {
		p.Trading.MaxLeverage = 1
	}
	if p.Trading.MaxLeverage != 1 {
		return errors.New("trading.max_leverage must stay 1 (the strategy protocol enforces 1x)")
	}
	if p.Trading.PollIntervalSec <= 0 {
		p.Trading.PollIntervalSec = 60
	}
	return nil
}

// PerSymbolNotionalUSDT returns the fixed per-symbol notional (0 = size by
// equity × weight, the default dynamic mode).
func (p *Profile) PerSymbolNotionalUSDT() decimal.Decimal {
	if p.Trading.Mode == "fixed_notional" {
		return p.Trading.FixedNotionalUSDT
	}
	return decimal.Zero
}

// Validate checks the container: at least zero profiles, all names legal,
// every profile valid. The first invalid profile's error is wrapped with its
// name so callers can point at the offender.
func (c *Config) Validate() error {
	if c.Profiles == nil {
		c.Profiles = map[string]*Profile{}
	}
	for name, p := range c.Profiles {
		if !ValidProfileName(name) {
			return fmt.Errorf("profile name %q must be lowercase letters, digits, - or _ (1-32 chars)", name)
		}
		if p == nil {
			return fmt.Errorf("profile %q is empty", name)
		}
		if err := p.Validate(); err != nil {
			return fmt.Errorf("profile %q: %w", name, err)
		}
	}
	if c.DefaultProfile != "" {
		if _, ok := c.Profiles[c.DefaultProfile]; !ok {
			return fmt.Errorf("default_profile %q does not exist", c.DefaultProfile)
		}
	}
	return nil
}

// Names returns the sorted profile names.
func (c *Config) Names() []string {
	out := make([]string, 0, len(c.Profiles))
	for n := range c.Profiles {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Default returns the default profile name: the configured one, else the
// first in sorted order, else "".
func (c *Config) Default() string {
	if c.DefaultProfile != "" {
		if _, ok := c.Profiles[c.DefaultProfile]; ok {
			return c.DefaultProfile
		}
	}
	names := c.Names()
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// Load reads path; missing file returns a wrapped ErrNotExist so the wizard
// can offer first-run setup. A file with zero profiles is valid (setup mode).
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
# One file, N profiles: each profile = one strategy instance with its own
# token and exchange credentials. Replace every ⚠️ field, then run:
#   strategy-trader test -profile btc

default_profile: "btc"

profiles:
  btc:
    server:
      base_url: "https://strategy-api.example.com"   # ⚠️ the address published by the strategy service
      token: "axp_<paste-token-here>"                # ⚠️ generate on your account page after subscribing
    strategy: "axiom_btc"
    exchange:
      name: "binance"        # binance / okx / gate
      api_key: "..."         # ⚠️ exchange API key — trade permission only, withdrawals disabled
      api_secret: "..."
      passphrase: ""         # OKX only
      # base_url: ""         # optional: point at the exchange testnet/demo, e.g.
      #                      # "https://demo-fapi.binance.com" for Binance Futures Testnet
    trading:
      mode: "equity_weight"          # equity_weight (default) | fixed_notional
      fixed_notional_usdt: 0         # only for fixed_notional mode
      fixed_qty_base: 0              # only for daily fixed-quantity strategies
      max_total_notional_usdt: 0     # optional hard cap on total exposure (0 = off)
      max_leverage: 1
      dry_run: true                  # strongly recommended for your first run
      poll_interval_sec: 60
      on_expire: "flatten"           # flatten | hold after the subscription grace period

  # Add more strategies by copying the block above with a new profile name
  # and that strategy's token. Use a dedicated exchange sub-account per
  # strategy — profiles sharing one API key will conflict on position
  # reconciliation.
  # portfolio:
  #   server:
  #     base_url: "https://strategy-api.example.com"
  #     token: "axp_<paste-token-here>"
  #   strategy: "axiom_t1"
  #   exchange: { name: "binance", api_key: "...", api_secret: "..." }
  #   trading: { dry_run: true }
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
