package wrapper

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// M3U8 requests the device master playlist for adamID (which includes Hi-Res
// >48 kHz ALAC renditions). It acquires the manifest permit before the
// playback permit so queued /m3u8 calls never starve needed /key requests.
func (c *Client) M3U8(ctx context.Context, adamID string) (string, error) {
	var body struct {
		M3U8 string `json:"m3u8"`
	}
	err := c.withPlaybackPermits(ctx, "/m3u8", []*semaphore{c.manifestLimit, c.playbackLimit}, func() error {
		return c.get(ctx, "/m3u8", url.Values{"adamId": {adamID}}, &body)
	})
	return body.M3U8, err
}

// Lyrics fetches adamID's lyrics from the wrapper's GET /lyrics endpoint.
func (c *Client) Lyrics(ctx context.Context, adamID string, opts LyricsRequestOptions) (string, error) {
	query := url.Values{"adamId": {adamID}, "syllable": {"0"}}
	if opts.Syllable {
		query.Set("syllable", "1")
	}
	if opts.Language != "" {
		query.Set("language", opts.Language)
	}
	if opts.Script != "" {
		query.Set("script", opts.Script)
	}
	var body struct {
		Lyrics string `json:"lyrics"`
	}
	err := c.withPermit(ctx, c.dataLimit, func() error {
		return c.get(ctx, "/lyrics", query, &body)
	})
	return body.Lyrics, err
}

// WebPlayback fetches the AAC-LC web-player playlist URL for adamID via
// GET /webplayback.
func (c *Client) WebPlayback(ctx context.Context, adamID string) (string, error) {
	var body struct {
		M3U8 string `json:"m3u8"`
	}
	err := c.withPermit(ctx, c.dataLimit, func() error {
		return c.get(ctx, "/webplayback", url.Values{"adamId": {adamID}}, &body)
	})
	return body.M3U8, err
}

// License exchanges a base64 Widevine challenge for a base64 license via
// POST /license.
func (c *Client) License(ctx context.Context, adamID, challenge, uri string) (string, error) {
	return c.LicenseWithDRM(ctx, adamID, challenge, uri, "")
}

// LicenseWithDRM exchanges a base64 DRM challenge for a base64 license via
// POST /license, optionally specifying drmType ("wv" for Widevine, "pr" for
// PlayReady).
func (c *Client) LicenseWithDRM(ctx context.Context, adamID, challenge, uri, drmType string) (string, error) {
	payload := map[string]string{
		"adamId":    adamID,
		"challenge": challenge,
		"uri":       uri,
	}
	if drmType != "" {
		payload["drm-type"] = drmType
	}
	var body struct {
		License string `json:"license"`
	}
	err := c.withPermit(ctx, c.dataLimit, func() error {
		data, err := c.call(ctx, http.MethodPost, "/license", nil, payload)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &body); err != nil {
			return fmt.Errorf("%w: wrapper /license data: %v", ErrWrapperResponse, err)
		}
		return nil
	})
	if err == nil && body.License == "" {
		err = fmt.Errorf("%w: wrapper /license reply has no license", ErrWrapperResponse)
	}
	return body.License, err
}
