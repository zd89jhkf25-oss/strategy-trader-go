package exchange

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// flexDec unmarshals a JSON string or number into a decimal.Decimal.
type flexDec struct {
	decimal.Decimal
}

func (f *flexDec) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		f.Decimal = decimal.Zero
		return nil
	}
	if s[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		s = strings.TrimSpace(v)
	}
	if s == "" {
		f.Decimal = decimal.Zero
		return nil
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return err
	}
	f.Decimal = d
	return nil
}

// flexStr unmarshals a JSON string, number or bool into a string.
type flexStr string

func (f *flexStr) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if s[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*f = flexStr(v)
		return nil
	}
	*f = flexStr(s)
	return nil
}

// flexBool unmarshals a JSON bool, string ("true"/"false") or number into a bool.
type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = false
		return nil
	}
	if s[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		s = strings.TrimSpace(v)
	}
	switch strings.ToLower(s) {
	case "true", "1", "yes":
		*f = true
	default:
		*f = false
	}
	return nil
}

func (f flexBool) bool() bool { return bool(f) }

func dec(s string) decimal.Decimal {
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil {
		return decimal.Zero
	}
	return d
}

func decVal(v flexDec) decimal.Decimal { return v.Decimal }

func absDec(d decimal.Decimal) decimal.Decimal {
	if d.IsNegative() {
		return d.Neg()
	}
	return d
}

func roundDownStep(v, step decimal.Decimal) decimal.Decimal {
	if step.IsZero() {
		return v
	}
	return v.Div(step).Floor().Mul(step)
}

// convertBaseQty converts a base-asset quantity into the exchange order quantity
// (contracts for Gate/OKX, base quantity for Binance), rounded down to the
// instrument step, and returns both the order quantity and base-asset quantity.
func convertBaseQty(inst Instrument, qty decimal.Decimal) (orderQty, baseQty decimal.Decimal, err error) {
	if !qty.IsPositive() {
		return decimal.Zero, decimal.Zero, fmt.Errorf("order quantity must be positive: %s", qty.String())
	}
	orderQty = roundDownStep(inst.ToOrderQty(qty), inst.StepSize)
	if !orderQty.IsPositive() {
		return decimal.Zero, decimal.Zero, fmt.Errorf("quantity %s rounds to zero order quantity (step %s)", qty.String(), inst.StepSize.String())
	}
	baseQty = inst.ToBaseQty(orderQty)
	return orderQty, baseQty, nil
}

func normalizeSide(side string) (string, string, error) {
	u := strings.ToUpper(strings.TrimSpace(side))
	switch u {
	case "BUY":
		return u, "buy", nil
	case "SELL":
		return u, "sell", nil
	default:
		return "", "", fmt.Errorf("invalid order side %q", side)
	}
}

func normalizeBaseURL(u, def string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return def
	}
	return strings.TrimRight(u, "/")
}

func ensureHTTPClient(c *http.Client) *http.Client {
	if c == nil {
		return &http.Client{Timeout: 15 * time.Second}
	}
	return c
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

const maxExchangeResponseBytes = 16 << 20 // 16 MiB

func transportAPIError(err error) *APIError {
	return &APIError{Status: 0, Code: "NETWORK", Message: err.Error(), Retryable: true}
}

// executeRequest performs one HTTP round-trip and maps transport failures to a
// retryable APIError. HTTP status/body error mapping is venue-specific.
func executeRequest(ctx context.Context, hc *http.Client, req *http.Request) (int, []byte, error) {
	resp, err := hc.Do(req.WithContext(ctx))
	if err != nil {
		return 0, nil, transportAPIError(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxExchangeResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, transportAPIError(err)
	}
	if len(body) > maxExchangeResponseBytes {
		return resp.StatusCode, nil, transportAPIError(fmt.Errorf("exchange response body exceeds %d bytes", maxExchangeResponseBytes))
	}
	return resp.StatusCode, body, nil
}

func msTime(v flexStr) time.Time {
	if strings.TrimSpace(string(v)) == "" {
		return time.Time{}
	}
	d := dec(string(v))
	if d.IsZero() {
		return time.Time{}
	}
	return time.UnixMilli(d.IntPart())
}

func secondsTime(v flexStr) time.Time {
	s := strings.TrimSpace(string(v))
	if s == "" {
		return time.Time{}
	}
	d := dec(s)
	if d.IsZero() {
		return time.Time{}
	}
	return time.UnixMilli(d.Mul(decimal.NewFromInt(1000)).IntPart())
}

func apiErrorWithNotFound(status int, code, msg string) *APIError {
	return &APIError{Status: status, Code: code, Message: msg, NotFound: true}
}

// clientIDMapper maps a caller-supplied client order id to the venue wire id and
// back. The mapping is deterministic for a given input and remembers renames
// caused by sanitization so the original caller id round-trips in Order.
type clientIDMapper struct {
	mu           sync.Mutex
	wireToCaller map[string]string
}

func newClientIDMapper() *clientIDMapper {
	return &clientIDMapper{wireToCaller: make(map[string]string)}
}

func (m *clientIDMapper) wire(callerID, prefix string) string {
	sanitized := SanitizeClientID(callerID)
	if sanitized == "" && callerID != "" {
		h := fnv.New32a()
		_, _ = h.Write([]byte(callerID))
		sanitized = fmt.Sprintf("%08x", h.Sum32())
	}
	if sanitized == "" {
		sanitized = fmt.Sprintf("c%d", time.Now().UnixMilli())
	}
	maxSuffix := 28
	if prefix != "" {
		maxSuffix = 28 - len(prefix)
		if maxSuffix < 1 {
			maxSuffix = 1
		}
	}
	if len(sanitized) > maxSuffix {
		sanitized = sanitized[:maxSuffix]
	}
	w := prefix + sanitized
	m.mu.Lock()
	m.wireToCaller[w] = callerID
	m.mu.Unlock()
	return w
}

func (m *clientIDMapper) caller(wire, prefix string) string {
	if wire == "" {
		return ""
	}
	m.mu.Lock()
	v, ok := m.wireToCaller[wire]
	m.mu.Unlock()
	if ok {
		return v
	}
	if prefix != "" && strings.HasPrefix(wire, prefix) {
		return strings.TrimPrefix(wire, prefix)
	}
	return wire
}
