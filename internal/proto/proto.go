// Package proto carries the wire contract shared with the strategy data
// service: target-position state snapshots, policy hints and error codes.
package proto

import "time"

// SymbolTarget is one symbol row of a strategy state snapshot.
type SymbolTarget struct {
	Symbol    string  `json:"symbol"`
	TargetPos int     `json:"target_pos"`
	Weight    float64 `json:"weight"`
	// ETF schema fields: populated when unmarshaling etf-targets.v1 payloads
	// (dual-parse); targets.v1 payloads leave them zero/nil.
	Action       string   `json:"action,omitempty"`        // target | hold
	TargetWeight *float64 `json:"target_weight,omitempty"` // signed; only for action=target
}

// Policy is the server-side execution policy hint attached to a snapshot.
type Policy struct {
	MaxLeverage int    `json:"max_leverage"`
	GraceHours  int    `json:"grace_hours"`
	OnExpire    string `json:"on_expire"`
	// Sizing tells etf-targets.v1 consumers which position formula applies:
	// "notional" (qty = weight × your notional ÷ price) or "fixed_unit"
	// (qty = weight × your fixed base quantity). Empty for targets.v1.
	Sizing string `json:"sizing,omitempty"`
}

// DefaultSchema is the schema kind of the built-in target-position contract.
const DefaultSchema = "targets.v1"

// SchemaETF is the daily ETF-flow strategy contract: absolute signed target
// weights plus an explicit hold action (which targets.v1 cannot express).
const SchemaETF = "etf-targets.v1"

const (
	ActionTarget = "target"
	ActionHold   = "hold"
)

// StateResponse is a verified strategy state snapshot.
type StateResponse struct {
	StrategyID      string         `json:"strategy_id"`
	StrategyVersion string         `json:"strategy_version"`
	ParamsHash      string         `json:"-"`
	Schema          string         `json:"schema,omitempty"`
	Seq             int64          `json:"seq"`
	BarCloseTime    time.Time      `json:"bar_close_time"`
	IssuedAt        time.Time      `json:"issued_at"`
	IntervalMin     int            `json:"interval_min"`
	ExpiresAt       *time.Time     `json:"expires_at,omitempty"`
	Policy          *Policy        `json:"policy,omitempty"`
	Symbols         []SymbolTarget `json:"symbols"`
}

// StrategyInfo describes one strategy in the public strategy list.
type StrategyInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	ParamsHash  string `json:"-"`
	IntervalMin int    `json:"interval_min"`
	Description string `json:"description,omitempty"`
	Schema      string `json:"schema,omitempty"`
}

// SubscriptionInfo is the token-bound subscription view from /v1/open/me.
type SubscriptionInfo struct {
	StrategyID   string     `json:"strategy_id"`
	StrategyName string     `json:"strategy_name"`
	Status       string     `json:"status"` // active | expired | revoked
	StartsAt     *time.Time `json:"starts_at,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	Active       bool       `json:"active"`
	GraceUntil   *time.Time `json:"grace_until,omitempty"`
}

// ErrorResponse is the JSON error envelope returned by the service.
type ErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Service error codes (stable strings; match them, never parse messages).
const (
	ErrUnauthorized        = "unauthorized"
	ErrKeyForbidden        = "key_forbidden"
	ErrSubscriptionExpired = "subscription_expired"
	ErrRateLimited         = "rate_limited"
	ErrStrategyUnavailable = "strategy_unavailable"
	ErrNotFound            = "not_found"
	ErrBadRequest          = "bad_request"
	ErrConflict            = "conflict"

	// Open API (bearer token) error codes.
	ErrOpenTokenInvalid = "openapi_token_invalid"
	ErrOpenTokenRevoked = "openapi_token_revoked"
)
