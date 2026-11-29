package wrapper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

var (
	// ErrTokenUnsupported indicates GET /token answered 404 (wrapper without
	// /token support).
	ErrTokenUnsupported = errors.New("the wrapper has no /token endpoint")
	// ErrNoToken indicates GET /token answered 503 (no logged-in account).
	ErrNoToken = errors.New("the wrapper has no music token: no account is logged in")
)

const maxTokenReply = 64 << 10

const (
	tokenSupportUnknown int32 = iota
	tokenSupported
	tokenUnsupported
)

// TokenQuery selects which account's token GET /token should return on a
// multi-account wrapper-manager. Both fields are optional.
type TokenQuery struct {
	Instance string
	Region   string
}

// TokenReply is the data object returned by GET /token.
type TokenReply struct {
	Region        string `json:"region"`
	MusicToken    string `json:"music_token"`
	RefreshedAt   int64  `json:"refreshed_at"`
	NextRefreshAt int64  `json:"next_refresh_at"`
}

// AccountsResult is the result of [Client.Accounts]: the ready accounts known
// to the wrapper and whether the wrapper supports GET /token.
type AccountsResult struct {
	Accounts       []Instance
	TokenSupported bool
}

// Token calls GET /token with optional ?instance= and/or ?region= parameters.
// Returns [ErrTokenUnsupported] on 404 and [ErrNoToken] on 503 {code: 503}.
// Errors never include the raw reply body so the music token is never leaked.
func (c *Client) Token(ctx context.Context, q TokenQuery) (TokenReply, error) {
	const endpoint = "/token"
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	target := c.base.JoinPath(endpoint)
	params := url.Values{}
	if id := strings.TrimSpace(q.Instance); id != "" {
		params.Set("instance", id)
	}
	if reg := strings.TrimSpace(q.Region); reg != "" {
		params.Set("region", reg)
	}
	target.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		return TokenReply{}, fmt.Errorf("build wrapper %s request: %w", endpoint, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return TokenReply{}, c.requestError(ctx, endpoint, c.timeout, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenReply))
	if err != nil {
		return TokenReply{}, fmt.Errorf("read wrapper %s reply: %w", endpoint, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		c.tokenSupport.Store(tokenUnsupported)
		return TokenReply{}, ErrTokenUnsupported
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return TokenReply{}, fmt.Errorf("%w: wrapper %s: HTTP %d, a %d-byte reply that is not JSON", ErrWrapperResponse, endpoint, resp.StatusCode, len(raw))
	}
	if resp.StatusCode == http.StatusServiceUnavailable && env.Code == http.StatusServiceUnavailable {
		return TokenReply{}, ErrNoToken
	}
	if resp.StatusCode != http.StatusOK || env.Code != 0 {
		return TokenReply{}, &ReplyError{Endpoint: endpoint, HTTPStatus: resp.StatusCode, Code: env.Code, Msg: env.Msg}
	}
	var out TokenReply
	if err := json.Unmarshal(env.Data, &out); err != nil {
		return TokenReply{}, fmt.Errorf("%w: wrapper %s data does not have the reply's shape", ErrWrapperResponse, endpoint)
	}
	c.tokenSupport.Store(tokenSupported)
	return out, nil
}

// MusicToken is a convenience wrapper around [Client.Token] selecting by
// instance ID (empty for the default/single account).
func (c *Client) MusicToken(ctx context.Context, instance string) (TokenReply, error) {
	return c.Token(ctx, TokenQuery{Instance: instance})
}

// Accounts lists the wrapper's ready accounts (normalizing a bare wrapper-lite
// into a single synthetic instance when instances are not listed) and probes
// GET /token once to determine TokenSupported.
func (c *Client) Accounts(ctx context.Context) (AccountsResult, error) {
	st, err := c.Status(ctx)
	if err != nil {
		return AccountsResult{}, err
	}
	var ready []Instance
	switch {
	case st.Listed:
		for _, in := range st.Instances {
			if in.Ready {
				ready = append(ready, in)
			}
		}
	case len(st.Regions) > 0:
		ready = []Instance{{Region: st.Regions[0], Name: st.Name, Ready: true}}
	}
	if len(ready) > 0 && c.tokenSupport.Load() == tokenSupportUnknown {
		_, err := c.Token(ctx, TokenQuery{Instance: ready[0].ID, Region: ready[0].Region})
		if err != nil && !errors.Is(err, ErrTokenUnsupported) && !errors.Is(err, ErrNoToken) {
			return AccountsResult{}, err
		}
	}
	return AccountsResult{
		Accounts:       ready,
		TokenSupported: c.tokenSupport.Load() == tokenSupported,
	}, nil
}
