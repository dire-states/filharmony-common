package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// UnreachableError means the daemon could not be reached at all.
type UnreachableError struct {
	Component, URL string
	Cause          error
}

func (e *UnreachableError) Error() string {
	return fmt.Sprintf("%s is unreachable at %s: %v", e.Component, e.URL, e.Cause)
}

func (e *UnreachableError) Unwrap() error { return e.Cause }

// NotConfiguredError means the front end's config names no such daemon.
type NotConfiguredError struct{ Component string }

func (e *NotConfiguredError) Error() string {
	return fmt.Sprintf("%s is not configured", e.Component)
}

// ToolError is an error the daemon returned: the tool ran (or was rejected)
// and said why.
type ToolError struct {
	Component, Tool string
	Code            int // HTTP status
	Message         string
}

func (e *ToolError) Error() string {
	if e.Tool == "" {
		return fmt.Sprintf("%s: %s", e.Component, e.Message)
	}
	return e.Message
}

// Client talks to one daemon.
type Client struct {
	Component string
	URL       string // as configured: http://host:port or unix:///path

	base  string
	token string
	http  *http.Client
}

// NewClient returns a client for the daemon at url with token.
func NewClient(component, url, token string) *Client {
	c := &Client{Component: component, URL: url, token: token, base: strings.TrimRight(url, "/"), http: &http.Client{}}
	if path, ok := strings.CutPrefix(url, "unix://"); ok {
		// The host is only a placeholder: the dialer goes to the socket.
		c.base = "http://unix"
		c.http.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}}
	}
	return c
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, tool string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &UnreachableError{Component: c.Component, URL: c.URL, Cause: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return &UnreachableError{Component: c.Component, URL: c.URL, Cause: err}
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("HTTP %s", resp.Status)
		}
		if resp.StatusCode == http.StatusUnauthorized {
			e.Error = "unauthorized: check the token_file for " + c.Component
		}
		return &ToolError{Component: c.Component, Tool: tool, Code: resp.StatusCode, Message: e.Error}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s reply: %w", c.Component, err)
	}
	return nil
}

// metaTimeout bounds the status and tool list requests, which a healthy
// daemon answers at once. Tool calls are not bounded here: some wait for a
// job or a message, so their caller's context decides.
var metaTimeout = 10 * time.Second

// meta runs a status or tool list request under metaTimeout. A daemon that
// accepts the connection and never answers counts as unreachable.
func (c *Client) meta(ctx context.Context, path string, out any) error {
	mctx, cancel := context.WithTimeout(ctx, metaTimeout)
	defer cancel()
	err := c.do(mctx, http.MethodGet, path, nil, "", out)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return &UnreachableError{Component: c.Component, URL: c.URL, Cause: fmt.Errorf("no answer within %s", metaTimeout)}
	}
	return err
}

// Status fetches /v1/status.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	var st Status
	if err := c.meta(ctx, "/v1/status", &st); err != nil {
		return nil, err
	}
	if st.Protocol != Protocol {
		return &st, fmt.Errorf("%s speaks control protocol %d, not %d", c.Component, st.Protocol, Protocol)
	}
	return &st, nil
}

// Tools fetches /v1/tools.
func (c *Client) Tools(ctx context.Context) ([]Tool, error) {
	var ts []Tool
	return ts, c.meta(ctx, "/v1/tools", &ts)
}

// Call runs a tool with in as its arguments (RawArgs passes JSON through).
func (c *Client) Call(ctx context.Context, tool string, in any) (json.RawMessage, error) {
	if in == nil {
		in = struct{}{}
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out struct {
		Result json.RawMessage `json:"result"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/call/"+tool, bytes.NewReader(body), tool, &out); err != nil {
		return nil, err
	}
	return out.Result, nil
}

// RawArgs passes a JSON argument string through unchanged.
type RawArgs string

func (j RawArgs) MarshalJSON() ([]byte, error) {
	if !json.Valid([]byte(j)) {
		return nil, fmt.Errorf("arguments are not valid JSON: %s", string(j))
	}
	return []byte(j), nil
}

// IsUnreachable reports whether err means the daemon could not be reached.
func IsUnreachable(err error) bool {
	_, ok := errors.AsType[*UnreachableError](err)
	return ok
}
