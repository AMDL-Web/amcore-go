// Package ampapi implements a hardened, rate-limited Apple Music AMP API and
// WebPlayback client shared across Apple Music downloaders and players.
package ampapi

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultAPIBase is Apple Music's internal web-player API host.
	DefaultAPIBase = "https://amp-api.music.apple.com"
	// DefaultWebPlayerBase is the Apple Music web player origin used for JWT scraping.
	DefaultWebPlayerBase = "https://music.apple.com"
	// DefaultWebPlaybackURL is the AAC-LC WebPlayback endpoint.
	DefaultWebPlaybackURL = "https://play.music.apple.com/WebObjects/MZPlay.woa/wa/webPlayback"
	// DefaultWebLicenseURL is the Widevine WebPlayback license endpoint.
	DefaultWebLicenseURL = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense"
)

// Config configures a Client. Zero fields receive safe production defaults.
type Config struct {
	HTTPClient             *http.Client
	Logger                 *slog.Logger
	Language               string
	TokenTTL               time.Duration
	MaxParallelRequests    int
	RequestsPerSecond      int
	RequestBurst           int
	DeveloperTokenProvider DeveloperTokenProvider
	Gate                   *RequestGate
	RetryDelay             func(http.Header) time.Duration

	// Optional endpoint overrides (useful for testing or custom gateways).
	APIBase           string
	WebPlayerBase     string
	WebPlaybackURL    string
	WebLicenseURL     string
	AllowedAPIHosts   []string
	AllowInsecureHTTP bool
}

// Client is a concurrent-safe Apple Music AMP API & WebPlayback client.
type Client struct {
	http             *http.Client
	logger           *slog.Logger
	language         string
	tokenTTL         time.Duration
	gate             *RequestGate
	retryDelay       func(http.Header) time.Duration
	devTokenProvider DeveloperTokenProvider

	apiBase           string
	webPlayerBase     string
	webPlaybackURL    string
	webLicenseURL     string
	allowedHosts      map[string]struct{}
	allowInsecureHTTP bool

	webToken tokenCache

	buildMu  sync.RWMutex
	webBuild string

	// Multi-account AccountStorefront cache keyed by SHA-256(mediaUserToken).
	accountMu          sync.RWMutex
	accountStorefronts map[[sha256.Size]byte]string
}

// NewClient constructs a Client with strict redirect protection, shared
// rate-limiting, single-flight token caching, and multi-account storefront caching.
func NewClient(cfg Config) *Client {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	lang := strings.TrimSpace(cfg.Language)
	if lang == "" {
		lang = "en-US"
	}
	ttl := cfg.TokenTTL
	if ttl <= 0 {
		ttl = defaultTokenTTL
	}
	apiBase := strings.TrimRight(firstNonEmpty(cfg.APIBase, DefaultAPIBase), "/")
	webBase := strings.TrimRight(firstNonEmpty(cfg.WebPlayerBase, DefaultWebPlayerBase), "/")
	playbackURL := firstNonEmpty(cfg.WebPlaybackURL, DefaultWebPlaybackURL)
	licenseURL := firstNonEmpty(cfg.WebLicenseURL, DefaultWebLicenseURL)

	allowedHosts := make(map[string]struct{}, len(DefaultAllowedAPIHosts)+len(cfg.AllowedAPIHosts)+4)
	for _, h := range DefaultAllowedAPIHosts {
		allowedHosts[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	for _, h := range cfg.AllowedAPIHosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			allowedHosts[h] = struct{}{}
		}
	}
	for _, raw := range []string{apiBase, playbackURL, licenseURL} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			allowedHosts[strings.ToLower(u.Hostname())] = struct{}{}
		}
	}

	var hc http.Client
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	} else {
		hc.Timeout = 30 * time.Second
	}
	hc.CheckRedirect = makeCheckRedirect(allowedHosts, cfg.AllowInsecureHTTP)

	gate := cfg.Gate
	if gate == nil {
		maxPar := cfg.MaxParallelRequests
		if maxPar <= 0 {
			maxPar = 4
		}
		rps := cfg.RequestsPerSecond
		if rps <= 0 {
			rps = 4
		}
		burst := cfg.RequestBurst
		if burst <= 0 {
			burst = 6
		}
		gate = NewRequestGate(maxPar, rps, burst)
	}

	retryDelay := cfg.RetryDelay
	if retryDelay == nil {
		retryDelay = DefaultRetryDelay
	}

	c := &Client{
		http:               &hc,
		logger:             logger,
		language:           lang,
		tokenTTL:           ttl,
		gate:               gate,
		retryDelay:         retryDelay,
		devTokenProvider:   cfg.DeveloperTokenProvider,
		apiBase:            apiBase,
		webPlayerBase:      webBase,
		webPlaybackURL:     playbackURL,
		webLicenseURL:      licenseURL,
		allowedHosts:       allowedHosts,
		allowInsecureHTTP:  cfg.AllowInsecureHTTP,
		accountStorefronts: make(map[[sha256.Size]byte]string),
	}
	c.webToken.fetch = c.fetchWebToken
	return c
}

// RequestGate returns the client's shared Apple request gate so callers fetching
// playlists or covers can reuse the same concurrency and 429 cooldown pool.
func (c *Client) RequestGate() *RequestGate {
	return c.gate
}

// WebBuild returns the Apple Music web player build string captured alongside
// the scraped developer token (e.g. "2644.9.0-external"), or "" if not scraped.
func (c *Client) WebBuild() string {
	c.buildMu.RLock()
	defer c.buildMu.RUnlock()
	return c.webBuild
}

// DeveloperToken returns a valid cached (or freshly acquired) developer JWT.
func (c *Client) DeveloperToken(ctx context.Context) (string, error) {
	return c.webToken.get(ctx)
}

func (c *Client) doAppleRequest(ctx context.Context, req *http.Request, rateLimited bool) (*http.Response, error) {
	return c.gate.DoWith429Retry(ctx, c.http, req, rateLimited, c.retryDelay)
}

func (c *Client) get(ctx context.Context, endpoint string, params url.Values, out any) error {
	return c.getWithUserToken(ctx, endpoint, params, "", out)
}

func (c *Client) getWithUserToken(ctx context.Context, endpoint string, params url.Values, mediaUserToken string, out any) error {
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}
	resp, err := c.doWithWebAuth(ctx, appleRequest{
		method:         http.MethodGet,
		url:            endpoint,
		mediaUserToken: mediaUserToken,
	})
	if err != nil {
		return err
	}
	return decodeAPIResponse(resp, out)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
