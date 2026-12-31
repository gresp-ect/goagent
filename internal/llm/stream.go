package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// StreamEventKind identifies incremental chunks delivered during SSE streaming.
type StreamEventKind string

const (
	StreamThinking  StreamEventKind = "thinking"
	StreamText      StreamEventKind = "text"
	StreamToolDelta StreamEventKind = "tool_delta"
)

// StreamEvent describes one incremental update from a streaming LLM response.
type StreamEvent struct {
	Kind      StreamEventKind
	Text      string // incremental thinking or text delta
	ToolName  string // current tool call name when Kind == StreamToolDelta
	ToolBytes int    // accumulated argument bytes for the current tool call
}

// StreamCallback receives incremental updates during CompleteStream.
type StreamCallback func(StreamEvent)

// StreamingProvider is an optional extension implemented by providers that
// support real-time SSE streaming.
type StreamingProvider interface {
	Provider
	CompleteStream(ctx context.Context, req Request, onDelta StreamCallback) (*Response, error)
}

// CompleteWithStream calls CompleteStream when supported and onDelta is non-nil,
// otherwise falls back transparently to Complete.
func CompleteWithStream(ctx context.Context, p Provider, req Request, onDelta StreamCallback) (*Response, error) {
	if onDelta != nil {
		if sp, ok := p.(StreamingProvider); ok {
			return sp.CompleteStream(ctx, req, onDelta)
		}
	}
	return p.Complete(ctx, req)
}

// DoSSE sends an HTTP POST JSON request expecting a Server-Sent Events stream.
// If the server responds with a non-SSE JSON body (for example, a proxy that
// ignores stream:true), DoSSE returns (rawBody, false, nil) so the caller can
// fall back to standard JSON decoding.
func DoSSE(ctx context.Context, client *http.Client, url string, headers map[string]string, body any, onEvent func(event, data string) error) ([]byte, bool, error) {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, false, fmt.Errorf("encode request: %w", err)
		}
		r = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, r)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("http %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if err != nil {
			return nil, false, fmt.Errorf("read response: %w", err)
		}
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
		return nil, false, apiErr
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "text/event-stream") {
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if err != nil {
			return nil, false, fmt.Errorf("read response: %w", err)
		}
		return data, false, nil
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var (
		curEvent  string
		dataLines []string
	)
	dispatch := func() error {
		if curEvent == "" && len(dataLines) == 0 {
			return nil
		}
		ev := curEvent
		data := strings.Join(dataLines, "\n")
		curEvent = ""
		dataLines = dataLines[:0]
		if onEvent != nil {
			return onEvent(ev, data)
		}
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := dispatch(); err != nil {
				return nil, true, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, found := strings.Cut(line, ":")
		if !found {
			field = line
			val = ""
		} else {
			val = strings.TrimPrefix(val, " ")
		}
		switch field {
		case "event":
			curEvent = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, true, fmt.Errorf("read sse stream: %w", err)
	}
	if err := dispatch(); err != nil {
		return nil, true, err
	}
	return nil, true, nil
}
