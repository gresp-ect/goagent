package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// APIError is a non-2xx response from a model API.
type APIError struct {
	StatusCode int
	Type       string
	Message    string
	RetryAfter time.Duration
	Body       string
}

func (e *APIError) Error() string {
	if e.Type != "" {
		return fmt.Sprintf("llm api %d (%s): %s", e.StatusCode, e.Type, e.Message)
	}
	return fmt.Sprintf("llm api %d: %s", e.StatusCode, e.Message)
}

// Retryable reports whether an API error is transient.
func (e *APIError) Retryable() bool {
	switch e.StatusCode {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly,
		http.StatusTooManyRequests, 500, 502, 503, 504, 529:
		return true
	}
	return false
}

// RetryOptions configures RetryProvider.
type RetryOptions struct {
	MaxRetries int
	BaseDelay  time.Duration
	MaxDelay   time.Duration
	OnRetry    func(attempt int, delay time.Duration, err error)
}

// RetryProvider adds exponential backoff with jitter to any Provider.
type RetryProvider struct {
	Inner Provider
	Opt   RetryOptions
}

// NewRetryProvider wraps inner with retry semantics.
func NewRetryProvider(inner Provider, opt RetryOptions) *RetryProvider {
	if opt.MaxRetries < 0 {
		opt.MaxRetries = 0
	}
	if opt.BaseDelay <= 0 {
		opt.BaseDelay = 2 * time.Second
	}
	if opt.MaxDelay <= 0 {
		opt.MaxDelay = 60 * time.Second
	}
	return &RetryProvider{Inner: inner, Opt: opt}
}

func (r *RetryProvider) Name() string { return r.Inner.Name() }

func (r *RetryProvider) Complete(ctx context.Context, req Request) (*Response, error) {
	return r.CompleteStream(ctx, req, nil)
}

func (r *RetryProvider) CompleteStream(ctx context.Context, req Request, onDelta StreamCallback) (*Response, error) {
	var lastErr error
	for attempt := 0; attempt <= r.Opt.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := r.delayFor(attempt, lastErr)
			if r.Opt.OnRetry != nil {
				r.Opt.OnRetry(attempt, delay, lastErr)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		emitted := false
		var wrapped StreamCallback
		if onDelta != nil {
			wrapped = func(ev StreamEvent) {
				emitted = true
				onDelta(ev)
			}
		}
		resp, err := CompleteWithStream(ctx, r.Inner, req, wrapped)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		// Never silently retry after streaming tokens have already reached the UI.
		if emitted || !IsRetryable(err) || ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("after %d attempts: %w", r.Opt.MaxRetries+1, lastErr)
}

func (r *RetryProvider) delayFor(attempt int, err error) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return apiErr.RetryAfter
	}
	d := float64(r.Opt.BaseDelay) * math.Pow(2, float64(attempt-1))
	if d > float64(r.Opt.MaxDelay) {
		d = float64(r.Opt.MaxDelay)
	}
	// ±20% jitter.
	jitter := (randFloat()*0.4 - 0.2) * d
	return time.Duration(d + jitter)
}

// IsRetryable classifies errors as transient.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable()
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection reset", "connection refused", "broken pipe", "eof",
		"tls handshake timeout", "server closed idle connection", "temporary failure",
		"i/o timeout", "unexpected eof", "no such host",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// IsContextOverflow reports whether err indicates the prompt exceeded the
// provider's context window or token limit.
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusRequestEntityTooLarge {
			return true
		}
		if apiErr.StatusCode != http.StatusBadRequest && apiErr.StatusCode != http.StatusUnprocessableEntity && apiErr.StatusCode != http.StatusRequestEntityTooLarge {
			return false
		}
	}
	msg := strings.ToLower(err.Error())
	if apiErr != nil {
		msg += " " + strings.ToLower(apiErr.Type+" "+apiErr.Message+" "+apiErr.Body)
	}
	for _, needle := range []string{
		"context_length_exceeded",
		"maximum context length",
		"prompt is too long",
		"input is too long",
		"too many tokens",
		"exceeds the model's maximum context",
		"exceeds the maximum context",
		"context window",
		"reduce the length of the messages",
		"request too large",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func randFloat() float64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return float64(v>>11) / float64(1<<53)
}

// DoJSON performs an HTTP JSON request and decodes a 2xx response.
func DoJSON(ctx context.Context, client *http.Client, method, url string, headers map[string]string, body, out any) ([]byte, error) {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		r = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http %s: %w", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{StatusCode: resp.StatusCode, Body: string(data)}
		parseAPIError(apiErr, data)
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
				apiErr.RetryAfter = time.Duration(secs) * time.Second
			} else if when, err := http.ParseTime(ra); err == nil {
				if d := time.Until(when); d > 0 {
					apiErr.RetryAfter = d
				}
			}
		}
		return nil, apiErr
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("decode response: %w (body: %s)", err, truncate(string(data), 500))
		}
	}
	return data, nil
}

func parseAPIError(apiErr *APIError, data []byte) {
	var envelope struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &envelope); err == nil {
		apiErr.Type = envelope.Error.Type
		if apiErr.Type == "" {
			apiErr.Type = envelope.Type
		}
		apiErr.Message = envelope.Error.Message
		if apiErr.Message == "" {
			apiErr.Message = envelope.Message
		}
	}
	if apiErr.Message == "" {
		apiErr.Message = truncate(string(data), 500)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// NewCallID returns a unique tool-call identifier.
func NewCallID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

// NormalizeToolInput ensures tool inputs are valid JSON objects.
func NormalizeToolInput(raw json.RawMessage) json.RawMessage {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return json.RawMessage(`{}`)
	}
	return raw
}
