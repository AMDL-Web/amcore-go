package wrapper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	replyNeedsTwoStep = 2

	msgAlreadyLoggedIn = "already login"
	msgLoginTimeout    = "login timeout"
	msgLoginFailed     = "login failed"
	msgNoPendingLogin  = "no pending login"
	msgNoSuchAccount   = "no such account"
	msgAccountLimit    = "account limit reached"

	twoStepWindow = 75 * time.Second
)

type loginBody struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Code     string `json:"code,omitempty"`
}

type credentials struct {
	username string
	password string
}

type loginSession struct {
	credentials
	verifying bool
	expiry    *time.Timer
	expires   time.Time
}

type loginBook struct {
	mu       sync.Mutex
	window   time.Duration
	active   map[string]struct{}
	sessions map[string]*loginSession

	now       func() time.Time
	afterFunc func(time.Duration, func()) *time.Timer
}

func (b *loginBook) begin(username string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, busy := b.active[username]; busy {
		for id, session := range b.sessions {
			if session.username == username && !session.verifying {
				b.drop(id)
				break
			}
		}
	}
	if _, busy := b.active[username]; busy {
		return ErrLoginPending
	}
	if b.active == nil {
		b.active = make(map[string]struct{})
	}
	b.active[username] = struct{}{}
	return nil
}

func (b *loginBook) abandon(username string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.active, username)
}

func (b *loginBook) park(username, password string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		b.abandon(username)
		return "", fmt.Errorf("create login id: %w", err)
	}
	id := hex.EncodeToString(raw[:])
	window := b.window
	if window <= 0 {
		window = twoStepWindow
	}
	session := &loginSession{credentials: credentials{username: username, password: password}}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions == nil {
		b.sessions = make(map[string]*loginSession)
	}
	b.sessions[id] = session
	now, afterFunc := b.now, b.afterFunc
	if now == nil {
		now = time.Now
	}
	if afterFunc == nil {
		afterFunc = time.AfterFunc
	}
	session.expires = now().Add(window)
	session.expiry = afterFunc(window, func() { b.expire(id) })
	return id, nil
}

func (b *loginBook) take(id string) (credentials, time.Time, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	session := b.sessions[id]
	if session == nil {
		return credentials{}, time.Time{}, ErrLoginSessionNotFound
	}
	if session.verifying {
		return credentials{}, time.Time{}, ErrLoginSessionBusy
	}
	session.verifying = true
	return session.credentials, session.expires, nil
}

func (b *loginBook) finish(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.drop(id)
}

func (b *loginBook) expire(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if session := b.sessions[id]; session != nil && !session.verifying {
		b.drop(id)
	}
}

func (b *loginBook) drop(id string) {
	session := b.sessions[id]
	if session == nil {
		return
	}
	session.expiry.Stop()
	session.password = ""
	delete(b.sessions, id)
	delete(b.active, session.username)
}

func (c *Client) requireLoginAPI(ctx context.Context) error {
	body, err := c.fetchStatus(ctx)
	if err != nil {
		return err
	}
	if body.ClientCount == nil {
		return ErrLoginUnsupported
	}
	return nil
}

func (c *Client) login(ctx context.Context, body loginBody) error {
	_, err := c.callWithin(ctx, c.loginTimeout, http.MethodPost, "/login", nil, body)
	return err
}

// StartLogin initiates an Apple ID login on wrapper-manager v2. When 2FA is
// required, returns [LoginStatusNeedsTwoStep] with a LoginID to pass to
// [Client.SubmitTwoStepCode].
func (c *Client) StartLogin(ctx context.Context, username, password string) (LoginResult, error) {
	if err := c.requireLoginAPI(ctx); err != nil {
		return LoginResult{}, err
	}
	if err := c.logins.begin(username); err != nil {
		return LoginResult{}, err
	}
	err := c.login(ctx, loginBody{Username: username, Password: password})
	var reply *ReplyError
	if errors.As(err, &reply) && reply.Code == replyNeedsTwoStep {
		id, err := c.logins.park(username, password)
		if err != nil {
			return LoginResult{}, err
		}
		return LoginResult{Status: LoginStatusNeedsTwoStep, LoginID: id}, nil
	}
	c.logins.abandon(username)
	if err != nil {
		return LoginResult{}, loginFailure(err)
	}
	return LoginResult{Status: LoginStatusLoggedIn}, nil
}

// SubmitTwoStepCode completes a pending 2FA login started by
// [Client.StartLogin]. The stored password is cleared as soon as verification
// finishes or the two-step window expires.
func (c *Client) SubmitTwoStepCode(ctx context.Context, loginID, code string) (LoginResult, error) {
	creds, expires, err := c.logins.take(loginID)
	if err != nil {
		return LoginResult{}, err
	}
	defer c.logins.finish(loginID)
	ctx, cancel := context.WithDeadline(ctx, expires.Add(c.loginTimeout))
	defer cancel()
	if err := c.login(ctx, loginBody{Username: creds.username, Password: creds.password, Code: code}); err != nil {
		return LoginResult{}, loginFailure(err)
	}
	return LoginResult{Status: LoginStatusLoggedIn}, nil
}

// Logout signs out username and removes its data on wrapper-manager v2.
func (c *Client) Logout(ctx context.Context, username string) error {
	return c.logout(ctx, map[string]string{"username": username})
}

// LogoutAccount signs out an account by its wrapper-manager instance UUID.
func (c *Client) LogoutAccount(ctx context.Context, id string) error {
	return c.logout(ctx, map[string]string{"id": id})
}

func (c *Client) logout(ctx context.Context, body map[string]string) error {
	if err := c.requireLoginAPI(ctx); err != nil {
		return err
	}
	_, err := c.call(ctx, http.MethodPost, "/logout", nil, body)
	var reply *ReplyError
	if errors.As(err, &reply) && reply.Msg == msgNoSuchAccount {
		return ErrAccountNotFound
	}
	return err
}

func loginFailure(err error) error {
	var reply *ReplyError
	switch {
	case errors.As(err, &reply):
		switch {
		case reply.Msg == msgAlreadyLoggedIn:
			return ErrAlreadyLoggedIn
		case reply.Msg == msgLoginTimeout:
			return ErrLoginTimeout
		case strings.HasPrefix(reply.Msg, msgAccountLimit):
			return ErrAccountLimit
		case strings.HasPrefix(reply.Msg, msgLoginFailed):
			return fmt.Errorf("%w: %s", ErrAuthenticationFailed, reply.Msg)
		case strings.HasPrefix(reply.Msg, msgNoPendingLogin):
			return ErrLoginSessionNotFound
		}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return ErrLoginTimeout
	}
	return err
}
