package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client is a thin JSON client for one service: a bearer token, an optional
// per-call deadline advertised to the service, and a bounded read. It never
// puts the token in a message, an error or a String(), because the suite's
// output is attached to a public issue.
type Client struct {
	baseURL  string
	token    string
	http     *http.Client
	deadline time.Duration
}

// NewClient builds a client for baseURL with the given bearer token. A zero
// timeout means the default (30s).
func NewClient(baseURL, token string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		token:    token,
		http:     &http.Client{Timeout: timeout + 5*time.Second},
		deadline: timeout,
	}
}

// URL returns the base URL, which is safe to log.
func (c *Client) URL() string { return c.baseURL }

// String deliberately omits the token.
func (c *Client) String() string { return "kit.Client{" + c.baseURL + "}" }

// Response is one reply: the status, the headers and the raw body (kept so a
// case can assert on bytes a decode would hide).
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Decode unmarshals the body into v.
func (r *Response) Decode(v any) error {
	if err := json.Unmarshal(r.Body, v); err != nil {
		return fmt.Errorf("decode %d response: %w (body: %s)", r.Status, err, truncate(r.Body, 400))
	}
	return nil
}

// OK reports a 2xx status.
func (r *Response) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Expect returns an error unless the status is one of want, naming the status
// and a short, token-free slice of the body.
func (r *Response) Expect(want ...int) error {
	for _, s := range want {
		if r.Status == s {
			return nil
		}
	}
	return fmt.Errorf("unexpected status %d (wanted %v): %s", r.Status, want, truncate(r.Body, 300))
}

// Do sends one request. body may be nil, a []byte sent verbatim, or anything
// JSON-marshalled. headers are added after the defaults, so a caller can
// override Content-Type or add Idempotency-Key.
func (c *Client) Do(ctx context.Context, method, path string, body any, headers map[string]string) (*Response, error) {
	var reader io.Reader
	switch b := body.(type) {
	case nil:
		// no body
	case []byte:
		reader = bytes.NewReader(b)
	case io.Reader:
		reader = b
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		reader = bytes.NewReader(raw)
	}

	url := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		url = c.baseURL + path
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "application/json")
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.deadline > 0 {
		req.Header.Set("Fleet-Deadline-Ms", fmt.Sprintf("%d", c.deadline.Milliseconds()))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// An http error can echo the URL; the URL carries no token.
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read %d response: %w", resp.StatusCode, err)
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

// Get is Do for a GET.
func (c *Client) Get(ctx context.Context, path string) (*Response, error) {
	return c.Do(ctx, http.MethodGet, path, nil, nil)
}

// Post is Do for a POST with a JSON body.
func (c *Client) Post(ctx context.Context, path string, body any) (*Response, error) {
	return c.Do(ctx, http.MethodPost, path, body, nil)
}

// Delete is Do for a DELETE.
func (c *Client) Delete(ctx context.Context, path string) (*Response, error) {
	return c.Do(ctx, http.MethodDelete, path, nil, nil)
}

// IsNotFound reports a 404, which several callers treat as success (a close of
// an already-closed session, for instance).
func IsNotFound(err error) bool {
	var e *StatusError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// StatusError is a non-2xx answer, for callers that want the code without
// parsing the body.
type StatusError struct {
	Status int
	Body   []byte
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("status %d: %s", e.Status, truncate(e.Body, 300))
}

// AsStatusError turns a Response that is not 2xx into a *StatusError, else nil.
func (r *Response) AsStatusError() error {
	if r.OK() {
		return nil
	}
	return &StatusError{Status: r.Status, Body: r.Body}
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
