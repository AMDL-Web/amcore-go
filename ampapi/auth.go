package ampapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultUserAgent         = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15"
	defaultTokenTTL          = 12 * time.Hour
	defaultTokenLeeway       = time.Hour
	tokenRefreshInterval     = time.Minute
	tokenRefreshLead         = 5 * time.Minute
	webPlayKidHeaderPrefix   = "eyJ0eXAiOiJKV1QiLCJhbGciOiJFUzI1NiIsImtpZCI6IldlYlBsYXlLaWQifQ."
)

var (
	// Matches both /assets/index~<hash>.js and /assets/index-<hash>.js bundles.
	indexJSPattern = regexp.MustCompile(`/assets/index[~-][^"'\s]+\.js`)
	jwtPattern     = regexp.MustCompile(`eyJ[A-Za-z0-9_\-=]{10,}\.[A-Za-z0-9_\-=]+\.[A-Za-z0-9_\-=]+`)
	webBuildRe     = regexp.MustCompile(`"(\d+\.\d+\.\d+-external)"`)
)

// DeveloperTokenProvider optionally supplies a developer JWT (e.g. a signed
// MusicKit token or cached KV token) before falling back to scraping music.apple.com.
// Returning an empty token with nil error falls back to scraping.
type DeveloperTokenProvider func(ctx context.Context, forceRefresh bool) (token string, expiresAt time.Time, err error)

// ParseJWTExpiry decodes the numeric "exp" claim from a JWT without verifying
// its signature. Returns (time.Time{}, false) if the token is malformed or has no exp.
func ParseJWTExpiry(jwt string) (time.Time, bool) {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(claims.Exp * 1000)), true
}

func jwtHasWebPlayKid(jwt string) bool {
	if strings.HasPrefix(jwt, webPlayKidHeaderPrefix) {
		return true
	}
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[0], "="))
	if err != nil {
		return false
	}
	var hdr struct {
		Kid string `json:"kid"`
	}
	return json.Unmarshal(raw, &hdr) == nil && hdr.Kid == "WebPlayKid"
}

// extractWebPlayerJWT prefers a JWT bearing kid="WebPlayKid" (Apple's web player
// token) and falls back to the first well-formed JWT in jsBody.
func extractWebPlayerJWT(jsBody string) string {
	all := jwtPattern.FindAllString(jsBody, -1)
	if len(all) == 0 {
		return ""
	}
	for _, candidate := range all {
		if jwtHasWebPlayKid(candidate) {
			return candidate
		}
	}
	return all[0]
}

// tokenCache holds a single bearer token with single-flight refresh, real JWT
// expiry clamping, and compare-and-swap 401 invalidation.
type tokenCache struct {
	fetch func(ctx context.Context, forceRefresh bool) (token string, until time.Time, err error)

	refreshMu sync.Mutex
	mu        sync.Mutex
	value     string
	until     time.Time
}

func (t *tokenCache) get(ctx context.Context) (string, error) {
	if token, ok := t.current(); ok {
		return token, nil
	}
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	if token, ok := t.current(); ok {
		return token, nil
	}
	return t.refreshLocked(ctx, false)
}

func (t *tokenCache) forceRefresh(ctx context.Context, rejected string) (string, error) {
	t.invalidate(rejected)
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	if token, ok := t.current(); ok {
		return token, nil
	}
	return t.refreshLocked(ctx, true)
}

func (t *tokenCache) invalidate(rejected string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.value == rejected {
		t.value = ""
		t.until = time.Time{}
	}
}

func (t *tokenCache) refreshIfExpiring(ctx context.Context, lead time.Duration) error {
	if !t.expiring(lead) {
		return nil
	}
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	if !t.expiring(lead) {
		return nil
	}
	_, err := t.refreshLocked(ctx, true)
	return err
}

func (t *tokenCache) current() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.value != "" && time.Now().Before(t.until) {
		return t.value, true
	}
	return "", false
}

func (t *tokenCache) expiring(lead time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.value != "" && !time.Now().Before(t.until.Add(-lead))
}

func (t *tokenCache) refreshLocked(ctx context.Context, force bool) (string, error) {
	token, until, err := t.fetch(ctx, force)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	t.value = token
	t.until = until
	t.mu.Unlock()
	return token, nil
}

// computeCacheUntil derives the safe cache deadline from the token's real JWT
// exp (when present), an explicit provider expiresAt, and the configured TTL.
func computeCacheUntil(now time.Time, token string, providerExp time.Time, fallbackTTL time.Duration) time.Time {
	if fallbackTTL <= 0 {
		fallbackTTL = defaultTokenTTL
	}
	until := now.Add(fallbackTTL / 2)

	if !providerExp.IsZero() && providerExp.After(now) {
		half := now.Add(providerExp.Sub(now) / 2)
		if half.Before(until) {
			until = half
		}
	}
	if exp, ok := ParseJWTExpiry(token); ok {
		safeExp := exp.Add(-defaultTokenLeeway)
		if safeExp.After(now) {
			half := now.Add(exp.Sub(now) / 2)
			if half.Before(safeExp) {
				safeExp = half
			}
			if safeExp.Before(until) {
				until = safeExp
			}
		} else if exp.After(now) {
			// Token expires within leeway: cache briefly until half its remaining life.
			until = now.Add(exp.Sub(now) / 2)
		}
	}
	return until
}

func (c *Client) fetchWebToken(ctx context.Context, forceRefresh bool) (string, time.Time, error) {
	now := time.Now()
	if c.devTokenProvider != nil {
		tok, exp, err := c.devTokenProvider(ctx, forceRefresh)
		if err != nil {
			c.logger.Warn("developer token provider failed; falling back to web player scrape", "error", err)
		} else if tok = strings.TrimSpace(tok); tok != "" {
			return tok, computeCacheUntil(now, tok, exp, c.tokenTTL), nil
		}
	}
	return c.scrapeWebToken(ctx)
}

func (c *Client) scrapeWebToken(ctx context.Context) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.webPlayerBase, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := c.doAppleRequest(ctx, req, false)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", time.Time{}, fmt.Errorf("ampapi: fetch Apple Music web player failed: %s", resp.Status)
	}
	body, err := ReadLimited(resp.Body, maxWebPlayerPageBytes)
	if err != nil {
		return "", time.Time{}, err
	}

	paths := indexJSPattern.FindAllString(string(body), -1)
	if len(paths) == 0 {
		return "", time.Time{}, fmt.Errorf("ampapi: cannot find Apple Music index js bundle")
	}

	seen := make(map[string]struct{}, len(paths))
	for _, jsPath := range paths {
		if _, dup := seen[jsPath]; dup {
			continue
		}
		seen[jsPath] = struct{}{}

		jsURL := strings.TrimRight(c.webPlayerBase, "/") + jsPath
		jsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, jsURL, nil)
		if err != nil {
			return "", time.Time{}, err
		}
		jsReq.Header.Set("User-Agent", defaultUserAgent)
		jsResp, err := c.doAppleRequest(ctx, jsReq, false)
		if err != nil {
			return "", time.Time{}, err
		}
		jsBody, readErr := func() ([]byte, error) {
			defer jsResp.Body.Close()
			if jsResp.StatusCode >= 300 {
				return nil, fmt.Errorf("ampapi: fetch Apple Music web player script %s failed: %s", jsPath, jsResp.Status)
			}
			return ReadLimited(jsResp.Body, maxWebPlayerJSBytes)
		}()
		if readErr != nil {
			return "", time.Time{}, readErr
		}
		jsText := string(jsBody)
		if token := extractWebPlayerJWT(jsText); token != "" {
			if m := webBuildRe.FindStringSubmatch(jsText); len(m) == 2 {
				c.buildMu.Lock()
				c.webBuild = m[1]
				c.buildMu.Unlock()
			}
			return token, computeCacheUntil(time.Now(), token, time.Time{}, c.tokenTTL), nil
		}
	}
	return "", time.Time{}, fmt.Errorf("ampapi: cannot find Apple Music authorization token in %d index bundles", len(seen))
}

// RunTokenRefresher proactively refreshes the cached web-player token shortly
// before expiry. It only refreshes a token that has already been fetched at
// least once and stops when ctx is cancelled.
func (c *Client) RunTokenRefresher(ctx context.Context) {
	c.runTokenRefresher(ctx, tokenRefreshInterval)
}

func (c *Client) runTokenRefresher(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.webToken.refreshIfExpiring(ctx, tokenRefreshLead); err != nil {
				c.logger.Warn("proactive web token refresh failed; keeping cached token until expiry", "error", err)
			}
		}
	}
}

type appleRequest struct {
	method          string
	url             string
	body            []byte
	mediaUserToken  string
	userTokenHeader string
}

func (c *Client) doWithWebAuth(ctx context.Context, r appleRequest) (*http.Response, error) {
	parsedURL, err := url.Parse(r.url)
	if err != nil {
		return nil, err
	}
	if err := validateAuthURL(parsedURL, c.allowedHosts, c.allowInsecureHTTP); err != nil {
		return nil, err
	}
	send := func(token string) (*http.Response, error) {
		var body io.Reader
		if r.body != nil {
			body = bytes.NewReader(r.body)
		}
		req, err := http.NewRequestWithContext(ctx, r.method, r.url, body)
		if err != nil {
			return nil, err
		}
		if r.body != nil {
			payload := r.body
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(payload)), nil
			}
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if r.mediaUserToken != "" {
			hdr := r.userTokenHeader
			if hdr == "" {
				hdr = "Media-User-Token"
			}
			req.Header.Set(hdr, r.mediaUserToken)
		}
		req.Header.Set("Origin", "https://music.apple.com")
		req.Header.Set("Referer", "https://music.apple.com/")
		req.Header.Set("User-Agent", defaultUserAgent)
		return c.doAppleRequest(ctx, req, true)
	}

	token, err := c.webToken.get(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := send(token)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	_ = resp.Body.Close()

	fresh, err := c.webToken.forceRefresh(ctx, token)
	if err != nil {
		return nil, err
	}
	return send(fresh)
}
