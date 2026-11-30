package wrapperhost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// LoginResult is one step of signing an Apple Account in to the wrapper.
// Credentials are accepted in memory only; implementations must never log
// them. Token is set only once SignedIn is true.
type LoginResult struct {
	NeedsCode bool   `json:"needsCode,omitempty"`
	SignedIn  bool   `json:"signedIn,omitempty"`
	Message   string `json:"message,omitempty"`
	Token     string `json:"token,omitempty"`
	Region    string `json:"region,omitempty"`
	Account   string `json:"account,omitempty"`
	// Instance is the wrapper's canonical instance ID for the signed-in
	// account, when the wrapper has IDs.
	Instance string `json:"instance,omitempty"`
	Next     int64  `json:"next,omitempty"`
}

// Login starts signing appleID in to the active wrapper. It answers either
// NeedsCode, when Apple asks for two-factor authentication, or a signed-in
// result. The same password is passed again to SubmitCode; wrapper-manager's
// API has no separate login session handle.
func (h *Host) Login(ctx context.Context, appleID, password string) (LoginResult, error) {
	return h.loginStep(ctx, appleID, password, "")
}

// SubmitCode completes a sign-in for which Login answered NeedsCode.
func (h *Host) SubmitCode(ctx context.Context, appleID, password, code string) (LoginResult, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return LoginResult{}, errors.New("enter the verification code")
	}
	return h.loginStep(ctx, appleID, password, code)
}

func (h *Host) loginStep(ctx context.Context, appleID, password, code string) (LoginResult, error) {
	appleID = strings.TrimSpace(appleID)
	if appleID == "" || password == "" {
		return LoginResult{}, errors.New("enter Apple ID and password")
	}
	reply, ep, err := h.login(ctx, appleID, password, code)
	if err != nil {
		return LoginResult{}, err
	}
	switch reply.Code {
	case 2:
		return LoginResult{NeedsCode: true, Message: firstNonEmpty(reply.Msg, "enter the verification code sent to your device")}, nil
	case 0:
		tok, err := h.loginToken(ctx, ep, firstNonEmpty(reply.Data.LoginID, appleID))
		if err != nil {
			return LoginResult{}, err
		}
		return LoginResult{
			SignedIn: true,
			Token:    tok.Token,
			Region:   tok.Region,
			Account:  firstNonEmpty(tok.Account, reply.Data.LoginID, appleID),
			Instance: tok.Instance,
			Next:     tok.Next,
		}, nil
	default:
		msg := strings.TrimSpace(reply.Msg)
		if msg == "" {
			msg = fmt.Sprintf("sign-in failed (code %d)", reply.Code)
		}
		return LoginResult{Message: msg}, nil
	}
}

// loginToken waits briefly for the account the wrapper just registered to
// become ready and returns its media-user-token.
func (h *Host) loginToken(ctx context.Context, ep Endpoint, instance string) (Token, error) {
	var last error
	for range 12 {
		selector := instance
		canonical := ""
		accountName := ""
		if acct, err := h.resolveAccount(ctx, ep, instance); err == nil {
			canonical = acct.ID
			accountName = acct.Name
			if canonical != "" {
				selector = canonical
			}
		}
		tok, err := h.fetchTokenFrom(ctx, ep.URL, ep.Key, ep.Mode, selector)
		if err == nil && tok.Token != "" {
			if tok.Instance == "" {
				tok.Instance = canonical
			}
			if accountName != "" && (tok.Account == "" || tok.Account == canonical) {
				tok.Account = accountName
			}
			return tok, nil
		}
		last = err
		select {
		case <-ctx.Done():
			return Token{}, ctx.Err()
		case <-time.After(350 * time.Millisecond):
		}
	}
	if last == nil {
		last = errors.New("wrapper returned no token")
	}
	return Token{}, last
}
