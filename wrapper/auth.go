package wrapper

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

// ErrUnauthorized indicates that the wrapper gateway or reverse proxy rejected
// the Bearer key (HTTP 401 without a wrapper JSON envelope, or with a
// WWW-Authenticate: Bearer challenge). It is non-retryable.
var ErrUnauthorized error = unauthorizedError{}

type unauthorizedError struct{}

func (unauthorizedError) Error() string {
	return "the wrapper refused the key (HTTP 401); check wrapper token"
}

// NonRetryable reports true so retry loops stop immediately on auth failure.
func (unauthorizedError) NonRetryable() bool { return true }

// WithToken configures a dynamic Bearer key reader called on every request.
// An empty return value sends no Authorization header.
func WithToken(token func() string) ClientOption {
	return func(c *Client) { c.token = token }
}

// WithStaticToken configures a fixed Bearer key sent on every request.
func WithStaticToken(token string) ClientOption {
	return WithToken(func() string { return token })
}

type tokenTransport struct {
	token func() string
	next  http.RoundTripper
}

func (t tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.token != nil {
		if token := strings.TrimSpace(t.token()); token != "" {
			req = req.Clone(req.Context())
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	// A wrapper's own 401 carries its {code, msg} envelope without a Bearer
	// challenge; a gateway/proxy 401 sends WWW-Authenticate: Bearer or no
	// wrapper envelope.
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	bearer := strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("WWW-Authenticate"))), "bearer")
	var env envelope
	if !bearer && json.Unmarshal(raw, &env) == nil && env.Msg != "" {
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return resp, nil
	}
	return nil, ErrUnauthorized
}

// GenerateKey returns a cryptographically random API key (32 random bytes,
// unpadded base64url) suitable for wrapper Bearer auth.
func GenerateKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// NormalizeAddress completes a user-typed wrapper address: adds http:// when
// no scheme is present and strips trailing slashes.
func NormalizeAddress(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if s != "" && !strings.Contains(s, "://") {
		s = "http://" + s
	}
	return s
}

const workersDevHint = "workers.dev is blocked in mainland China: bind a custom domain to the Worker and set the wrapper address to it"

type hintError struct {
	err  error
	hint string
}

func (e *hintError) Error() string { return e.err.Error() + "; " + e.hint }
func (e *hintError) Unwrap() error { return e.err }

func (c *Client) requestError(parent context.Context, endpoint string, timeout time.Duration, err error) error {
	out := formatRequestError(parent, endpoint, timeout, err)
	if c.workersDev && cutOff(err) {
		return &hintError{err: out, hint: workersDevHint}
	}
	return out
}

func cutOff(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &netErr) && netErr.Timeout())
}

func isWorkersDev(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "workers.dev" || strings.HasSuffix(host, ".workers.dev")
}
