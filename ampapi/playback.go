package ampapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	playUserHeader = "X-Apple-Music-User-Token"
	webAACLCFlavor = "28:ctrp256"
	// DefaultLyricsScript is the standard Latin transliteration script parameter.
	DefaultLyricsScript = "en-Latn"
)

var (
	// ErrNoLyrics indicates Apple returned a lyrics response with no TTML or text payload.
	ErrNoLyrics error = NonRetryableError("Apple Music returned no lyrics")
	// ErrNoWebPlaybackAsset indicates webPlayback returned no AAC-LC rendition.
	ErrNoWebPlaybackAsset error = NonRetryableError("Apple Music webPlayback returned no AAC-LC asset")
	// ErrNoEnhancedHLS indicates the catalog song carries no enhancedHls master playlist.
	ErrNoEnhancedHLS error = NonRetryableError("no enhanced hls manifest")
)

// PlaybackError represents a play.* HTTP 200 JSON response carrying a
// failureType instead of a playback asset or license.
//
// FailureType "2002" indicates a missing, invalid, or expired media-user-token
// (UserTokenRejected() == true). FailureTypes "3076" and "3077" indicate a
// track is unavailable or withdrawn in the account's region
// (UnavailableInRegion() == true, UserTokenRejected() == false).
type PlaybackError struct {
	Endpoint        string
	FailureType     string
	CustomerMessage string
}

func (e PlaybackError) Error() string {
	switch e.FailureType {
	case "2002":
		if e.CustomerMessage != "" {
			return fmt.Sprintf("Apple Music %s refused the media-user-token (failureType 2002: %s)", e.Endpoint, e.CustomerMessage)
		}
		return fmt.Sprintf("Apple Music %s refused the media-user-token (failureType 2002)", e.Endpoint)
	case "3076", "3077":
		if e.CustomerMessage != "" {
			return fmt.Sprintf("Apple Music %s track unavailable in region (failureType %s: %s)", e.Endpoint, e.FailureType, e.CustomerMessage)
		}
		return fmt.Sprintf("Apple Music %s track unavailable in region (failureType %s)", e.Endpoint, e.FailureType)
	default:
		if e.CustomerMessage != "" {
			return fmt.Sprintf("Apple Music %s rejected request (failureType %s: %s)", e.Endpoint, e.FailureType, e.CustomerMessage)
		}
		return fmt.Sprintf("Apple Music %s rejected request (failureType %s)", e.Endpoint, e.FailureType)
	}
}

// NonRetryable reports true: retrying the same request with the same token/song yields the same failure.
func (PlaybackError) NonRetryable() bool { return true }

// UserTokenRejected reports true ONLY when failureType is "2002" (invalid/expired token).
func (e PlaybackError) UserTokenRejected() bool { return e.FailureType == "2002" }

// UnavailableInRegion reports true when failureType is "3076" or "3077" (regional restriction / withdrawn).
func (e PlaybackError) UnavailableInRegion() bool {
	return e.FailureType == "3076" || e.FailureType == "3077"
}

// WebPlayback requests the AAC-LC WebPlayback HLS playlist URL for song adamID.
func (c *Client) WebPlayback(ctx context.Context, mediaUserToken, adamID string) (string, error) {
	body, err := json.Marshal(map[string]string{
		"salableAdamId": adamID,
		"language":      c.language,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		FailureType     json.RawMessage `json:"failureType"`
		CustomerMessage string          `json:"customerMessage"`
		SongList        []struct {
			HLSPlaylistURL string `json:"hls-playlist-url"`
			Assets         []struct {
				Flavor string `json:"flavor"`
				URL    string `json:"URL"`
			} `json:"assets"`
		} `json:"songList"`
	}
	if err := c.postPlayback(ctx, c.webPlaybackURL, mediaUserToken, body, &out); err != nil {
		return "", fmt.Errorf("webPlayback: %w", err)
	}
	if ft := parseFailureType(out.FailureType); ft != "" {
		return "", PlaybackError{
			Endpoint:        "webPlayback",
			FailureType:     ft,
			CustomerMessage: strings.TrimSpace(out.CustomerMessage),
		}
	}
	if len(out.SongList) == 0 {
		return "", ErrNoWebPlaybackAsset
	}
	song := out.SongList[0]
	if song.HLSPlaylistURL != "" {
		return song.HLSPlaylistURL, nil
	}
	for _, asset := range song.Assets {
		if asset.Flavor == webAACLCFlavor && asset.URL != "" {
			return asset.URL, nil
		}
	}
	return "", ErrNoWebPlaybackAsset
}

// UploadAsset requests the unencrypted M4A asset URL of an uploaded library
// song by its universalLibraryId. Apple answers a presigned blobstore URL,
// normally valid for a day; matched DRM-protected M4P assets are ignored.
func (c *Client) UploadAsset(ctx context.Context, mediaUserToken, libraryID string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"universalLibraryId": libraryID,
		"isLibrary":          true,
		"language":           c.language,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		FailureType     json.RawMessage `json:"failureType"`
		CustomerMessage string          `json:"customerMessage"`
		SongList        []struct {
			Assets []struct {
				URL      string `json:"URL"`
				Metadata struct {
					FileExtension string `json:"fileExtension"`
				} `json:"metadata"`
			} `json:"assets"`
		} `json:"songList"`
	}
	if err := c.postPlayback(ctx, c.webPlaybackURL, mediaUserToken, body, &out); err != nil {
		return "", fmt.Errorf("webPlayback upload: %w", err)
	}
	if ft := parseFailureType(out.FailureType); ft != "" {
		return "", PlaybackError{
			Endpoint:        "webPlayback",
			FailureType:     ft,
			CustomerMessage: strings.TrimSpace(out.CustomerMessage),
		}
	}
	for _, song := range out.SongList {
		for _, asset := range song.Assets {
			if asset.Metadata.FileExtension != "m4a" || asset.URL == "" {
				continue
			}
			if u, err := url.Parse(asset.URL); err == nil && u.Scheme == "https" && strings.HasSuffix(u.Hostname(), ".blobstore.apple.com") || strings.HasSuffix(u.Hostname(), "-blobstore.apple.com") {
				return asset.URL, nil
			}
		}
	}
	return "", NonRetryableError("Apple Music webPlayback returned no unencrypted upload asset")
}

// License exchanges a base64 Widevine challenge for a base64 Widevine license
// for keyURI of song adamID.
func (c *Client) License(ctx context.Context, mediaUserToken, adamID, challengeB64, keyURI string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"challenge":      challengeB64,
		"uri":            keyURI,
		"key-system":     "com.widevine.alpha",
		"adamId":         adamID,
		"isLibrary":      false,
		"user-initiated": true,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		FailureType     json.RawMessage `json:"failureType"`
		CustomerMessage string          `json:"customerMessage"`
		Status          int             `json:"status"`
		License         string          `json:"license"`
	}
	if err := c.postPlayback(ctx, c.webLicenseURL, mediaUserToken, body, &out); err != nil {
		return "", fmt.Errorf("acquireWebPlaybackLicense: %w", err)
	}
	if ft := parseFailureType(out.FailureType); ft != "" {
		return "", PlaybackError{
			Endpoint:        "acquireWebPlaybackLicense",
			FailureType:     ft,
			CustomerMessage: strings.TrimSpace(out.CustomerMessage),
		}
	}
	if out.License == "" {
		return "", fmt.Errorf("acquireWebPlaybackLicense: no license in answer (status %d)", out.Status)
	}
	return out.License, nil
}

func (c *Client) postPlayback(ctx context.Context, endpoint, mediaUserToken string, body []byte, out any) error {
	resp, err := c.doWithWebAuth(ctx, appleRequest{
		method:          http.MethodPost,
		url:             endpoint,
		body:            body,
		mediaUserToken:  mediaUserToken,
		userTokenHeader: playUserHeader,
	})
	if err != nil {
		return err
	}
	return decodeAPIResponse(resp, out)
}

func parseFailureType(raw json.RawMessage) string {
	v := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if v == "" || v == "null" {
		return ""
	}
	return v
}

// LyricsOptions controls language and transliteration script parameters for SongLyrics.
type LyricsOptions struct {
	// Language sets l[lyrics] (defaults to "en" when empty).
	Language string
	// Script sets l[script] (e.g. "en-Latn", "ja-Latn"). When empty, l[script] is omitted.
	Script string
}

// SongLyrics fetches a catalog song's TTML (or plain-text) lyrics directly from
// amp-api using the account's storefront and mediaUserToken. It tries
// /syllable-lyrics first and automatically falls back to /lyrics on HTTP 404
// or an empty payload.
func (c *Client) SongLyrics(ctx context.Context, mediaUserToken, storefront, id string, opts LyricsOptions) (string, error) {
	lang := strings.TrimSpace(opts.Language)
	if lang == "" {
		lang = "en"
	}
	params := url.Values{
		"l[lyrics]": {lang},
		"extend":    {"ttmlLocalizations"},
	}
	if script := strings.TrimSpace(opts.Script); script != "" {
		params.Set("l[script]", script)
	}

	doc, err := c.fetchSongLyricsEndpoint(ctx, mediaUserToken, storefront, id, "syllable-lyrics", params)
	if err == nil {
		return doc, nil
	}
	if IsNotFound(err) || errors.Is(err, ErrNoLyrics) {
		fallback, fbErr := c.fetchSongLyricsEndpoint(ctx, mediaUserToken, storefront, id, "lyrics", params)
		if fbErr == nil {
			return fallback, nil
		}
		if !IsNotFound(fbErr) && !errors.Is(fbErr, ErrNoLyrics) {
			return "", fbErr
		}
	}
	return "", err
}

func (c *Client) fetchSongLyricsEndpoint(ctx context.Context, mediaUserToken, storefront, id, subPath string, params url.Values) (string, error) {
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs/%s/%s", c.apiBase, storefront, id, subPath)
	var out struct {
		Data []struct {
			Attributes struct {
				TTMLLocalizations string `json:"ttmlLocalizations"`
				TTML              string `json:"ttml"`
				Text              string `json:"text"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.getWithUserToken(ctx, endpoint, params, mediaUserToken, &out); err != nil {
		return "", err
	}
	if len(out.Data) > 0 {
		a := out.Data[0].Attributes
		if doc := firstNonEmpty(a.TTMLLocalizations, a.TTML, a.Text); doc != "" {
			return doc, nil
		}
	}
	return "", ErrNoLyrics
}

// AccountStorefront returns the two-letter storefront code of the account
// associated with mediaUserToken, caching results per SHA-256(mediaUserToken)
// so multi-account workloads never thrash a single slot.
func (c *Client) AccountStorefront(ctx context.Context, mediaUserToken string) (string, error) {
	key := sha256.Sum256([]byte(mediaUserToken))
	c.accountMu.RLock()
	sf, ok := c.accountStorefronts[key]
	c.accountMu.RUnlock()
	if ok && sf != "" {
		return sf, nil
	}

	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.getWithUserToken(ctx, c.apiBase+"/v1/me/storefront", nil, mediaUserToken, &out); err != nil {
		return "", fmt.Errorf("read account storefront: %w", err)
	}
	if len(out.Data) == 0 || out.Data[0].ID == "" {
		return "", errors.New("read account storefront: Apple returned none")
	}
	sf = strings.ToLower(strings.TrimSpace(out.Data[0].ID))
	c.accountMu.Lock()
	c.accountStorefronts[key] = sf
	c.accountMu.Unlock()
	return sf, nil
}
