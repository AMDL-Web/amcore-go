package ampapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxCatalogResponseBytes  int64 = 64 << 20
	maxArtworkBytes          int64 = 64 << 20
	maxWebPlayerPageBytes    int64 = 16 << 20
	maxWebPlayerJSBytes      int64 = 64 << 20
	maxErrorBodyExcerptBytes int64 = 2048
	maxRedirects                   = 5
)

// DefaultAllowedAPIHosts are the Apple Music API hosts permitted to receive
// Authorization, Media-User-Token, Music-User-Token, and X-Apple-Music-User-Token.
var DefaultAllowedAPIHosts = []string{
	"amp-api.music.apple.com",
	"play.music.apple.com",
	"play.itunes.apple.com",
	"api.music.apple.com",
}

var sensitiveAuthHeaders = []string{
	"Authorization",
	"Media-User-Token",
	"Music-User-Token",
	"X-Apple-Music-User-Token",
}

var (
	// ErrRedirectLimit is returned when an HTTP request exceeds 5 redirects.
	ErrRedirectLimit = errors.New("ampapi: redirect limit exceeded")

	// ErrRedirectDisallowed is returned when a redirect violates HTTPS-only or
	// attempts to carry auth credentials off allowed Apple API hosts.
	ErrRedirectDisallowed = errors.New("ampapi: redirect blocked by security policy")

	// ErrDisallowedURL is returned when an authenticated request targets a
	// non-HTTPS scheme (unless AllowInsecureHTTP is enabled) or a host outside
	// the configured AllowedAPIHosts allowlist.
	ErrDisallowedURL = errors.New("ampapi: request URL blocked by security policy")
)

func validateAuthURL(u *url.URL, allowedHosts map[string]struct{}, allowInsecureHTTP bool) error {
	if u == nil {
		return fmt.Errorf("%w: nil URL", ErrDisallowedURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if !allowInsecureHTTP {
		if scheme != "https" {
			return fmt.Errorf("%w: non-HTTPS scheme %q", ErrDisallowedURL, u.Scheme)
		}
	} else if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q", ErrDisallowedURL, u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrDisallowedURL)
	}
	if _, ok := allowedHosts[host]; !ok {
		return fmt.Errorf("%w: refusing to send credentials to host %q", ErrDisallowedURL, host)
	}
	return nil
}

func hasSensitiveAuth(h http.Header) bool {
	for _, k := range sensitiveAuthHeaders {
		if h.Get(k) != "" {
			return true
		}
	}
	return false
}

func stripSensitiveAuth(h http.Header) {
	for _, k := range sensitiveAuthHeaders {
		h.Del(k)
	}
}

func makeCheckRedirect(allowedHosts map[string]struct{}, allowInsecureHTTP bool) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			stripSensitiveAuth(req.Header)
			return ErrRedirectLimit
		}
		if req.URL == nil {
			stripSensitiveAuth(req.Header)
			return ErrRedirectDisallowed
		}
		if !allowInsecureHTTP && !strings.EqualFold(req.URL.Scheme, "https") {
			stripSensitiveAuth(req.Header)
			return fmt.Errorf("%w: non-HTTPS redirect to %q", ErrRedirectDisallowed, req.URL.Scheme)
		}

		// Determine if the original or current request carried Apple credentials.
		authed := hasSensitiveAuth(req.Header)
		if !authed && len(via) > 0 {
			authed = hasSensitiveAuth(via[0].Header)
		}
		if authed {
			host := strings.ToLower(req.URL.Hostname())
			if _, ok := allowedHosts[host]; !ok {
				stripSensitiveAuth(req.Header)
				return fmt.Errorf("%w: refusing to forward credentials to host %q", ErrRedirectDisallowed, host)
			}
			// Re-apply auth headers only on verified allowed Apple API hosts (Go's
			// net/http strips Authorization across host changes by default).
			if len(via) > 0 {
				for _, k := range sensitiveAuthHeaders {
					if v := via[0].Header.Get(k); v != "" && req.Header.Get(k) == "" {
						req.Header.Set(k, v)
					}
				}
			}
		} else {
			stripSensitiveAuth(req.Header)
		}
		return nil
	}
}

// RequestError represents a non-2xx HTTP response from an Apple Music endpoint.
type RequestError struct {
	StatusCode int
	Status     string
	Path       string
	Body       string
	RetryAfter time.Duration
}

func (e RequestError) Error() string {
	resType, id, sf := parseCatalogPath(e.Path)
	st := e.statusText()
	switch {
	case id != "" && e.StatusCode == http.StatusNotFound:
		return fmt.Sprintf("Apple Music has no %s %s in storefront %s (%d)", singularCatalogType(resType), id, sf, e.StatusCode)
	case id != "":
		return fmt.Sprintf("Apple Music request for %s %s in storefront %s failed: %s", singularCatalogType(resType), id, sf, st)
	case sf != "":
		return fmt.Sprintf("Apple Music catalog %s request in storefront %s failed: %s", resType, sf, st)
	case e.Path != "":
		return fmt.Sprintf("Apple Music request %s failed: %s", e.Path, st)
	default:
		return fmt.Sprintf("Apple Music request failed: %s", st)
	}
}

// NotFound reports whether Apple returned HTTP 404.
func (e RequestError) NotFound() bool { return e.StatusCode == http.StatusNotFound }

// UserTokenRejected reports whether Apple rejected credentials with HTTP 401 or 403.
func (e RequestError) UserTokenRejected() bool {
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
}

// NonRetryable reports whether the status code is a deterministic client error
// (4xx other than 408 Request Timeout and 429 Too Many Requests).
func (e RequestError) NonRetryable() bool {
	return e.StatusCode >= 400 && e.StatusCode < 500 &&
		e.StatusCode != http.StatusRequestTimeout &&
		e.StatusCode != http.StatusTooManyRequests
}

// RetryDelay exposes Apple's Retry-After duration when provided.
func (e RequestError) RetryDelay() time.Duration { return e.RetryAfter }

// UpstreamBody returns the bounded raw response body excerpt for diagnostics.
func (e RequestError) UpstreamBody() string { return e.Body }

func (e RequestError) statusText() string {
	code := strconv.Itoa(e.StatusCode)
	if strings.HasPrefix(e.Status, code) {
		return e.Status
	}
	if text := http.StatusText(e.StatusCode); text != "" {
		return code + " " + text
	}
	return code
}

// NonRetryableError is a deterministic sentinel error implementing NonRetryable().
type NonRetryableError string

func (e NonRetryableError) Error() string      { return string(e) }
func (NonRetryableError) NonRetryable() bool   { return true }

// IsNotFound reports whether err (or a wrapped error) is an Apple 404 response.
func IsNotFound(err error) bool {
	var marker interface{ NotFound() bool }
	return errors.As(err, &marker) && marker.NotFound()
}

// IsUserTokenRejected reports whether err (or a wrapped error) indicates Apple
// rejected the caller's media-user-token (HTTP 401/403 or webPlayback failureType 2002).
func IsUserTokenRejected(err error) bool {
	var marker interface{ UserTokenRejected() bool }
	return errors.As(err, &marker) && marker.UserTokenRejected()
}

// IsRegionUnavailable reports whether err indicates a track is unavailable or
// withdrawn in the account's region (webPlayback failureType 3076 or 3077).
func IsRegionUnavailable(err error) bool {
	var marker interface{ UnavailableInRegion() bool }
	return errors.As(err, &marker) && marker.UnavailableInRegion()
}

var catalogTypeSingular = map[string]string{
	"albums": "album", "songs": "song", "artists": "artist",
	"playlists": "playlist", "stations": "station", "music-videos": "music video",
	"curators": "curator", "apple-curators": "curator", "genres": "genre",
	"activities": "activity",
}

func singularCatalogType(t string) string {
	if s, ok := catalogTypeSingular[t]; ok {
		return s
	}
	return t
}

func parseCatalogPath(path string) (resType, id, storefront string) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 4 || segs[0] != "v1" || segs[1] != "catalog" {
		return "", "", ""
	}
	resType, storefront = segs[3], segs[2]
	if len(segs) > 4 {
		id = segs[4]
	}
	return resType, id, storefront
}

func parseRetryAfterHeader(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		return 0
	}
	when, err := http.ParseTime(value)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

// ReadLimited reads up to limit bytes from r, failing if the stream exceeds limit.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("ampapi: upstream response exceeded limit of %d bytes", limit)
	}
	return raw, nil
}

func decodeJSONLimited(r io.Reader, limit int64, out any) error {
	raw, err := ReadLimited(r, limit)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func decodeAPIResponse(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyExcerptBytes))
		reqPath := ""
		if resp.Request != nil && resp.Request.URL != nil {
			reqPath = resp.Request.URL.Path
		}
		return RequestError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Path:       reqPath,
			Body:       strings.TrimSpace(string(body)),
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxCatalogResponseBytes))
		return nil
	}
	return decodeJSONLimited(resp.Body, maxCatalogResponseBytes, out)
}
