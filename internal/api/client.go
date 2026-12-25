// Package api is the lightweight client for the strategy service Open API:
// Bearer-token authentication, incremental state polling (since_seq / 304),
// bounded retries with backoff, and typed service error codes.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/zd89jhkf25-oss/strategy-trader-go/internal/proto"
)

// APIError carries the HTTP status plus the service's stable error code.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("api error %d/%s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("api error %d: %s", e.Status, e.Message)
}

// IsCode reports whether err carries the given stable service error code
// (e.g. proto.ErrSubscriptionExpired).
func IsCode(err error, code string) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == code
}

// MeInfo mirrors the /v1/open/me response envelope.
type MeInfo struct {
	AccountID    int64                  `json:"account_id"`
	StrategyID   string                 `json:"strategy_id"`
	Subscription proto.SubscriptionInfo `json:"subscription"`
}

// Client talks to one strategy service endpoint with one bearer token.
type Client struct {
	baseURL string
	token   string
	hc      *http.Client

	mu       sync.Mutex
	lastSeq  int64
	lastResp *proto.StateResponse

	// MaxRetries bounds automatic retries for transport errors, 429 and 5xx.
	MaxRetries int
	// RetryWait is the base backoff delay; it doubles per attempt.
	RetryWait time.Duration
}

// New builds a client for baseURL using the given bearer token.
func New(baseURL, token string, hc *http.Client) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" || !strings.HasPrefix(baseURL, "https://") && !strings.HasPrefix(baseURL, "http://") {
		return nil, fmt.Errorf("invalid server base url %q", baseURL)
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("empty api token")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{
		baseURL:    baseURL,
		token:      strings.TrimSpace(token),
		hc:         hc,
		MaxRetries: 2,
		RetryWait:  500 * time.Millisecond,
	}, nil
}

// BaseURL exposes the configured endpoint (for status displays).
func (c *Client) BaseURL() string { return c.baseURL }

// Strategies fetches the public strategy list (no auth).
func (c *Client) Strategies(ctx context.Context) ([]proto.StrategyInfo, error) {
	var out struct {
		Strategies []proto.StrategyInfo `json:"strategies"`
	}
	if err := c.getJSON(ctx, c.baseURL+"/v1/open/strategies", "", &out, false); err != nil {
		return nil, err
	}
	return out.Strategies, nil
}

// Me fetches the token-bound subscription view.
func (c *Client) Me(ctx context.Context) (MeInfo, error) {
	var out MeInfo
	if err := c.getJSON(ctx, c.baseURL+"/v1/open/me", c.token, &out, true); err != nil {
		return MeInfo{}, err
	}
	return out, nil
}

// State fetches the current strategy snapshot. It sends since_seq so an
// unchanged snapshot short-circuits with 304; the previously returned
// snapshot is then replayed so callers can treat State as always-current.
func (c *Client) State(ctx context.Context, strategyID string) (proto.StateResponse, error) {
	c.mu.Lock()
	since := c.lastSeq
	c.mu.Unlock()

	u := fmt.Sprintf("%s/v1/open/strategies/%s/state", c.baseURL, url.PathEscape(strategyID))
	if since > 0 {
		u += "?since_seq=" + fmt.Sprint(since)
	}
	var state proto.StateResponse
	notModified, err := c.getJSONState(ctx, u, &state)
	if err != nil {
		return proto.StateResponse{}, err
	}
	if notModified {
		c.mu.Lock()
		last := c.lastResp
		c.mu.Unlock()
		if last == nil {
			return proto.StateResponse{}, errors.New("api returned 304 without a prior snapshot")
		}
		// The replayed snapshot carries the ExpiresAt captured at fetch time,
		// and renewals do not bump seq. Near (or past) expiry, force one full
		// fetch — the server injects the live subscription expiry into every
		// 200 response — so a renewed subscription is honored immediately.
		if last.ExpiresAt != nil && time.Until(*last.ExpiresAt) < time.Hour {
			full := fmt.Sprintf("%s/v1/open/strategies/%s/state", c.baseURL, url.PathEscape(strategyID))
			var fresh proto.StateResponse
			nm2, err := c.getJSONState(ctx, full, &fresh)
			if err == nil && !nm2 {
				c.mu.Lock()
				c.lastSeq = fresh.Seq
				cp := fresh
				c.lastResp = &cp
				c.mu.Unlock()
				return fresh, nil
			}
		}
		return *last, nil
	}
	c.mu.Lock()
	c.lastSeq = state.Seq
	cp := state
	c.lastResp = &cp
	c.mu.Unlock()
	return state, nil
}

// getJSON performs an authenticated or public GET and decodes into out.
func (c *Client) getJSON(ctx context.Context, u, token string, out any, auth bool) error {
	var dummy bool
	_, err := c.doGet(ctx, u, token, out, auth, &dummy)
	return err
}

func (c *Client) getJSONState(ctx context.Context, u string, out *proto.StateResponse) (bool, error) {
	var notModified bool
	_, err := c.doGet(ctx, u, c.token, out, true, &notModified)
	return notModified, err
}

const maxResponseBytes = 16 << 20 // 16 MiB

// doGet performs one GET with bounded retries. notModified is set when the
// server answers 304 (only meaningful for state polling).
func (c *Client) doGet(ctx context.Context, u, token string, out any, auth bool, notModified *bool) (int, error) {
	retries := c.MaxRetries
	if retries < 0 {
		retries = 0
	}
	wait := c.RetryWait
	if wait <= 0 {
		wait = 500 * time.Millisecond
	}
	var status int
	var body []byte
	var err error
	for attempt := 0; ; attempt++ {
		status, body, err = c.once(ctx, u, token, auth)
		if err == nil && status != http.StatusTooManyRequests && status < 500 {
			break
		}
		if attempt >= retries || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
	if err != nil {
		return 0, err
	}
	if status == http.StatusNotModified {
		*notModified = true
		return status, nil
	}
	if status < 200 || status >= 300 {
		return status, decodeError(status, body)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return status, fmt.Errorf("parse api response: %w", err)
		}
	}
	return status, nil
}

func (c *Client) once(ctx context.Context, u, token string, auth bool) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if auth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, &APIError{Status: 0, Code: "NETWORK", Message: err.Error()}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, &APIError{Status: resp.StatusCode, Code: "NETWORK", Message: err.Error()}
	}
	if len(body) > maxResponseBytes {
		return resp.StatusCode, nil, &APIError{Status: resp.StatusCode, Code: "NETWORK", Message: "api response body too large"}
	}
	return resp.StatusCode, body, nil
}

func decodeError(status int, body []byte) error {
	var er proto.ErrorResponse
	if len(body) > 0 && json.Unmarshal(body, &er) == nil && er.Code != "" {
		return &APIError{Status: status, Code: er.Code, Message: er.Message}
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return &APIError{Status: status, Code: "", Message: msg}
}
