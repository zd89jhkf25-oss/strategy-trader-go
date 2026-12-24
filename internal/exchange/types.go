// Package exchange defines a unified perpetual-futures execution interface and
// adapters for Binance, Gate and OKX. All public quantities/prices are decimal
// strings/decimals; adapters convert base-asset quantities to contract counts
// where the exchange requires it.
package exchange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

type Instrument struct {
	Symbol       string          // strategy symbol, e.g. BTCUSDT
	ExchangeSym  string          // exchange-native symbol, e.g. BTC_USDT or BTC-USDT-SWAP
	StepSize     decimal.Decimal // base-asset step for Binance; contract step for others
	MinQty       decimal.Decimal
	MinNotional  decimal.Decimal
	TickSize     decimal.Decimal
	ContractSize decimal.Decimal // base-asset quantity per exchange order unit (1 for Binance)
}

// ToBaseQty converts an exchange order quantity to base-asset quantity.
func (in Instrument) ToBaseQty(orderQty decimal.Decimal) decimal.Decimal {
	if in.ContractSize.IsZero() {
		return orderQty
	}
	return orderQty.Mul(in.ContractSize)
}

// ToOrderQty converts a base-asset quantity to the exchange order quantity.
func (in Instrument) ToOrderQty(baseQty decimal.Decimal) decimal.Decimal {
	if in.ContractSize.IsZero() {
		return baseQty
	}
	return baseQty.Div(in.ContractSize)
}

// RoundDownBase returns baseQty rounded down to the instrument's tradable step
// (expressed in base-asset units).
func (in Instrument) RoundDownBase(baseQty decimal.Decimal) decimal.Decimal {
	step := in.StepSize
	if !in.ContractSize.IsZero() && !in.ContractSize.Equal(decimal.NewFromInt(1)) {
		// For contract-based venues StepSize is in contracts; convert to base.
		step = in.StepSize.Mul(in.ContractSize)
	}
	if step.IsZero() {
		return baseQty
	}
	return baseQty.Div(step).Floor().Mul(step)
}

type OrderRequest struct {
	Symbol        string
	Side          string          // BUY or SELL
	Qty           decimal.Decimal // base-asset quantity
	ClientOrderID string
	ReduceOnly    bool
}

type Order struct {
	Symbol          string
	ExchangeSym     string
	ClientOrderID   string
	ExchangeOrderID string
	Side            string          // BUY or SELL
	Qty             decimal.Decimal // base-asset ordered quantity
	FilledQty       decimal.Decimal // base-asset filled quantity
	AvgPrice        decimal.Decimal
	Status          string // NEW, PARTIALLY_FILLED, FILLED, CANCELED, REJECTED, EXPIRED
	ReduceOnly      bool
	UpdatedAt       time.Time
}

type Position struct {
	Symbol     string
	Side       int // +1 long, -1 short, 0 flat (flat positions omitted)
	Qty        decimal.Decimal
	EntryPrice decimal.Decimal
}

type Fill struct {
	Symbol          string
	ExchangeOrderID string
	ClientOrderID   string
	Side            string
	Price           decimal.Decimal
	Qty             decimal.Decimal
	Fee             decimal.Decimal
	FeeAsset        string // commission asset, e.g. "USDT" or "BNB" (empty when unknown)
	Time            time.Time
}

type Exchange interface {
	Name() string
	Metadata(ctx context.Context, symbol string) (Instrument, error)
	CheckAccountMode(ctx context.Context) (oneWay bool, err error)
	EnsureOneWay(ctx context.Context) error
	SetLeverage(ctx context.Context, symbol string, lev int) error
	Balance(ctx context.Context) (equity decimal.Decimal, err error)
	MarkPrice(ctx context.Context, symbol string) (decimal.Decimal, error)
	Positions(ctx context.Context) ([]Position, error)
	OpenOrders(ctx context.Context) ([]Order, error)
	PlaceOrder(ctx context.Context, req OrderRequest) (Order, error)
	QueryByClientID(ctx context.Context, symbol, clientOrderID string) (Order, error)
	Cancel(ctx context.Context, symbol, clientOrderID string) error
	UserTrades(ctx context.Context, since time.Time) ([]Fill, error)
}

// APIError is returned by adapters with retry/not-found classification.
type APIError struct {
	Status    int
	Code      string
	Message   string
	Retryable bool
	NotFound  bool
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("exchange error %d/%s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("exchange error %d: %s", e.Status, e.Message)
}

// IsNotFound reports whether an exchange query determined no such order.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.NotFound
}

// IsRetryable reports whether an exchange error is safe to retry after a query.
func IsRetryable(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Retryable
	}
	return false
}

// SanitizeClientID produces an alphanumeric client id <= 28 chars, safe for
// Binance, Gate and OKX. Callers must generate deterministically for idempotency.
func SanitizeClientID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 28 {
		out = out[:28]
	}
	return out
}

type Config struct {
	Name       string // binance | gate | okx
	APIKey     string
	APISecret  string
	Passphrase string // OKX only
	BaseURL    string
	HTTPClient *http.Client
}

// New creates an exchange adapter by name.
func New(cfg Config) (Exchange, error) {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	switch strings.ToLower(cfg.Name) {
	case "binance":
		return NewBinance(cfg), nil
	case "gate":
		return NewGate(cfg), nil
	case "okx":
		return NewOKX(cfg), nil
	default:
		return nil, fmt.Errorf("unsupported exchange %q", cfg.Name)
	}
}
