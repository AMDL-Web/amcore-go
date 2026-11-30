package wrapperhost

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Wrapper-account selection and refresh timing live here so host apps agree
// on them. A selector names one account exactly by the wrapper's instance ID
// or Apple ID; region codes are not selectors.

// SelectAccount chooses the account selector names. selector empty chooses
// the only ready account, or the first ready one when the wrapper holds more.
// Otherwise it must equal the instance ID or Apple ID exactly, compared
// without regard to case for Apple IDs.
func SelectAccount(accounts []Account, selector string) (Account, error) {
	ready := make([]Account, 0, len(accounts))
	for _, a := range accounts {
		if a.Ready {
			ready = append(ready, a)
		}
	}
	if len(ready) == 0 {
		return Account{}, &Error{Code: "signIn", Message: "the wrapper holds no ready account"}
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return ready[0], nil
	}
	for _, a := range ready {
		if a.ID == selector || (a.Name != "" && strings.EqualFold(a.Name, selector)) {
			return a, nil
		}
	}
	return Account{}, &Error{Code: "setup", Message: fmt.Sprintf("the wrapper holds no account %q", selector)}
}

const (
	// TokenRefreshSoonest keeps a token whose refresh time has long passed
	// from being asked again at once.
	TokenRefreshSoonest = time.Minute
	// TokenRefreshLatest keeps even a slowly refreshing wrapper watched.
	TokenRefreshLatest = time.Hour
	// TokenRefreshRetry is when a failed refresh is tried again.
	TokenRefreshRetry = 5 * time.Minute
	refreshSlack      = 3 * time.Second
)

// TokenRefreshDelay is when to ask again after the wrapper's next_refresh_at:
// a little after it, never sooner than a minute nor later than an hour.
func TokenRefreshDelay(nextRefreshAt int64, now time.Time) time.Duration {
	if nextRefreshAt <= 0 {
		return TokenRefreshLatest
	}
	d := time.Until(time.Unix(nextRefreshAt, 0).Add(refreshSlack))
	if d < TokenRefreshSoonest {
		return TokenRefreshSoonest
	}
	if d > TokenRefreshLatest {
		return TokenRefreshLatest
	}
	return d
}

// resolveAccount starts the active wrapper if needed, lists its accounts and
// applies the shared exact selection rules.
func (h *Host) resolveAccount(ctx context.Context, ep Endpoint, selector string) (Account, error) {
	if ep.Mode == "local" && h.isLocalNative() {
		return h.resolveLocalNativeAccount(selector)
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			Name      string    `json:"name"`
			Regions   []string  `json:"regions"`
			Instances []Account `json:"instances"`
		} `json:"data"`
	}
	if _, _, err := h.doWrapperJSON(ctx, "GET", ep.URL, ep.Key, "/status", nil, &env); err != nil {
		return Account{}, err
	}
	return SelectAccount(accountsFromStatus(env.Data.Instances, env.Data.Regions, env.Data.Name), selector)
}

// Token fetches one account's media-user-token from the active wrapper. The
// selector is exact (instance ID or Apple ID); the canonical instance ID is
// what is asked of the wrapper.
func (h *Host) Token(ctx context.Context, selector string) (Token, error) {
	if h.isLocalNative() {
		acct, err := h.resolveLocalNativeAccount(selector)
		if err != nil {
			return Token{}, err
		}
		ep, err := h.ensureLocalNativeEndpoint(ctx, acct.ID)
		if err != nil {
			return Token{}, err
		}
		tok, err := h.fetchTokenFrom(ctx, ep.URL, ep.Key, ep.Mode, acct.ID)
		if err != nil {
			return Token{}, err
		}
		tok.Account = firstNonEmpty(acct.Name, tok.Account, acct.ID)
		tok.Instance = acct.ID
		return tok, nil
	}
	ep, err := h.Endpoint(ctx)
	if err != nil {
		return Token{}, err
	}
	acct, err := h.resolveAccount(ctx, ep, selector)
	if err != nil {
		return Token{}, err
	}
	instance := acct.ID
	if instance == "" {
		instance = selector
	}
	tok, err := h.fetchTokenFrom(ctx, ep.URL, ep.Key, ep.Mode, instance)
	if err != nil {
		return Token{}, err
	}
	if tok.Account == "" {
		tok.Account = firstNonEmpty(acct.Name, acct.ID)
	}
	if tok.Instance == "" {
		tok.Instance = acct.ID
	}
	return tok, nil
}

// AccountToken is a watcher of one wrapper account. Apps call Refresh when
// they first need the token and RefreshIfDue as they use it; callbacks report
// what changed. It does not keep a goroutine of its own, so closing an app
// never strands one.
type AccountToken struct {
	host     *Host
	selector string
	onToken  func(Token)
	onError  func(error)

	next time.Time
}

// WatchAccountToken returns a watcher of selector. onToken is called after a
// successful refresh and onError after one that failed; neither receives the
// token except inside the Token value, and implementations must not log it.
func (h *Host) WatchAccountToken(selector string, onToken func(Token), onError func(error)) *AccountToken {
	return &AccountToken{host: h, selector: strings.TrimSpace(selector), onToken: onToken, onError: onError}
}

// Refresh asks the wrapper now and remembers when its answer is due again.
func (w *AccountToken) Refresh(ctx context.Context) (Token, error) {
	tok, err := w.host.Token(ctx, w.selector)
	if err != nil {
		w.next = time.Now().Add(TokenRefreshRetry)
		if w.onError != nil {
			w.onError(err)
		}
		return Token{}, err
	}
	w.next = time.Now().Add(TokenRefreshDelay(tok.Next, time.Now()))
	if w.onToken != nil {
		w.onToken(tok)
	}
	return tok, nil
}

// Due reports whether the token should be asked again.
func (w *AccountToken) Due(now time.Time) bool { return w.next.IsZero() || !now.Before(w.next) }

// Next is when the token should be asked again.
func (w *AccountToken) Next() time.Time { return w.next }

// RefreshIfDue refreshes only after Next.
func (w *AccountToken) RefreshIfDue(ctx context.Context) (Token, bool, error) {
	if !w.Due(time.Now()) {
		return Token{}, false, nil
	}
	tok, err := w.Refresh(ctx)
	return tok, err == nil, err
}
