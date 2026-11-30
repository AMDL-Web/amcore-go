package wrapperhost

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const loginSessionTTL = 5 * time.Minute

//go:embed login.html
var loginPageHTML string

// LoginOutcome is what a one-time loopback sign-in session ended with.
type LoginOutcome struct {
	SignedIn bool   `json:"signedIn"`
	Token    string `json:"token,omitempty"`
	Region   string `json:"region,omitempty"`
	Account  string `json:"account,omitempty"`
	Instance string `json:"instance,omitempty"`
	Next     int64  `json:"next,omitempty"`
}

type loginSession struct {
	id        string
	csrf      string
	createdAt time.Time
	done      chan LoginOutcome
	doneOnce  sync.Once
	release   func()
}

func (s *loginSession) finish(o LoginOutcome) {
	s.doneOnce.Do(func() {
		s.done <- o
		close(s.done)
		if s.release != nil {
			s.release()
		}
	})
}

// loopbackHTTP serves the ephemeral 127.0.0.1 sign-in UI under a random
// 128-bit secret prefix. Host apps may add their own loopback routes beside it.
type loopbackHTTP struct {
	ln      net.Listener
	srv     *http.Server
	mux     *http.ServeMux
	port    int
	secret  string
	wrapper *Host

	mu       sync.Mutex
	sessions map[string]*loginSession
}

func newLoopbackHTTP(h *Host) (*loopbackHTTP, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var sec [16]byte
	if _, err := rand.Read(sec[:]); err != nil {
		_ = ln.Close()
		return nil, err
	}
	lb := &loopbackHTTP{
		ln:       ln,
		port:     ln.Addr().(*net.TCPAddr).Port,
		secret:   hex.EncodeToString(sec[:]),
		wrapper:  h,
		mux:      http.NewServeMux(),
		sessions: map[string]*loginSession{},
	}
	prefix := "/" + lb.secret
	lb.mux.HandleFunc("GET "+prefix+"/login", lb.handleLoginPage)
	lb.mux.HandleFunc("GET "+prefix+"/login/info", lb.handleLoginInfo)
	lb.mux.HandleFunc("POST "+prefix+"/login/submit", lb.handleLoginSubmit)
	lb.srv = &http.Server{
		Handler:      lb.securityHeaders(lb.mux),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 120 * time.Second,
	}
	go func() {
		_ = lb.srv.Serve(ln)
	}()
	return lb, nil
}

func (h *loopbackHTTP) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func (h *loopbackHTTP) close() {
	h.mu.Lock()
	for id, s := range h.sessions {
		s.finish(LoginOutcome{SignedIn: false})
		delete(h.sessions, id)
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = h.srv.Shutdown(ctx)
}

// LoopbackPort is the port of the host's secret-prefixed loopback server.
func (h *Host) LoopbackPort() int { return h.lb.port }

// LoopbackSecret is the random URL prefix secret of the loopback server.
func (h *Host) LoopbackSecret() string { return h.lb.secret }

// Handle adds a loopback route under the secret prefix. The pattern is either
// a path such as "/cover/{name}" or a Go 1.22 method pattern such as
// "GET /cover/{name}". Register application routes before sharing the server.
func (h *Host) Handle(pattern string, handler http.HandlerFunc) {
	method, path, found := strings.Cut(pattern, " ")
	if !found {
		path = method
		method = ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	full := "/" + h.lb.secret + path
	if method != "" {
		full = method + " " + full
	}
	h.lb.mux.HandleFunc(full, handler)
}

// LoopbackURL returns the external URL of path under the secret prefix.
func (h *Host) LoopbackURL(path string) string {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return fmt.Sprintf("http://127.0.0.1:%d/%s%s", h.lb.port, h.lb.secret, path)
}

// StartLogin creates a one-time sign-in session and returns its loopback page
// and session ID.
func (h *Host) StartLogin() (loginURL, sessionID string, err error) {
	return h.lb.startLoginSession()
}

// WaitLogin waits for a sign-in session created by StartLogin.
func (h *Host) WaitLogin(ctx context.Context, sessionID string, timeout time.Duration) (LoginOutcome, error) {
	return h.lb.waitLoginSession(ctx, sessionID, timeout)
}

func (h *loopbackHTTP) startLoginSession() (loginURL, sessionID string, err error) {
	var idBytes, csrfBytes [16]byte
	if _, err = rand.Read(idBytes[:]); err != nil {
		return "", "", err
	}
	if _, err = rand.Read(csrfBytes[:]); err != nil {
		return "", "", err
	}
	sid := hex.EncodeToString(idBytes[:])
	sess := &loginSession{
		id:        sid,
		csrf:      hex.EncodeToString(csrfBytes[:]),
		createdAt: time.Now(),
		done:      make(chan LoginOutcome, 1),
		release:   h.wrapper.HoldBusy(),
	}

	h.mu.Lock()
	h.pruneSessionsLocked()
	h.sessions[sid] = sess
	h.mu.Unlock()

	time.AfterFunc(loginSessionTTL, func() {
		h.mu.Lock()
		if cur, ok := h.sessions[sid]; ok && cur == sess {
			delete(h.sessions, sid)
		}
		h.mu.Unlock()
		sess.finish(LoginOutcome{SignedIn: false})
	})

	loginURL = fmt.Sprintf("http://127.0.0.1:%d/%s/login?session=%s", h.port, h.secret, sid)
	return loginURL, sid, nil
}

func (h *loopbackHTTP) waitLoginSession(ctx context.Context, sessionID string, timeout time.Duration) (LoginOutcome, error) {
	h.mu.Lock()
	sess := h.sessions[sessionID]
	h.mu.Unlock()
	if sess == nil {
		return LoginOutcome{}, &Error{Code: "unavailable", Message: "login session not found or expired"}
	}
	if timeout <= 0 || timeout > loginSessionTTL {
		timeout = loginSessionTTL
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case out := <-sess.done:
		return out, nil
	case <-timer.C:
		h.mu.Lock()
		if cur, ok := h.sessions[sessionID]; ok && cur == sess {
			delete(h.sessions, sessionID)
		}
		h.mu.Unlock()
		sess.finish(LoginOutcome{SignedIn: false})
		return LoginOutcome{SignedIn: false}, nil
	case <-ctx.Done():
		return LoginOutcome{}, ctx.Err()
	}
}

func (h *loopbackHTTP) pruneSessionsLocked() {
	now := time.Now()
	for id, s := range h.sessions {
		if now.Sub(s.createdAt) > loginSessionTTL {
			s.finish(LoginOutcome{SignedIn: false})
			delete(h.sessions, id)
		}
	}
}

func (h *loopbackHTTP) activeSession(sid string) *loginSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneSessionsLocked()
	if sid != "" {
		return h.sessions[sid]
	}
	var latest *loginSession
	for _, s := range h.sessions {
		if latest == nil || s.createdAt.After(latest.createdAt) {
			latest = s
		}
	}
	return latest
}

func (h *loopbackHTTP) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	sess := h.activeSession(strings.TrimSpace(r.URL.Query().Get("session")))
	if sess == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, `<!doctype html><html><body style="font-family:-apple-system,sans-serif;padding:40px;text-align:center"><h2>登录会话已过期 / Login session expired</h2><p>请返回应用重新发起登录。<br>Please return to the app and start sign-in again.</p></body></html>`)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	page := strings.NewReplacer(
		"{{SESSION_ID}}", html.EscapeString(sess.id),
		"{{CSRF_TOKEN}}", html.EscapeString(sess.csrf),
		"{{SUBMIT_URL}}", "/"+h.secret+"/login/submit",
	).Replace(loginPageHTML)
	_, _ = io.WriteString(w, page)
}

func (h *loopbackHTTP) handleLoginInfo(w http.ResponseWriter, r *http.Request) {
	sess := h.activeSession(strings.TrimSpace(r.URL.Query().Get("session")))
	if sess == nil {
		writeLoopbackJSON(w, http.StatusGone, map[string]any{
			"status":  "error",
			"message": "登录会话已过期 / Login session expired",
		})
		return
	}
	writeLoopbackJSON(w, http.StatusOK, map[string]any{
		"sessionId": sess.id,
		"csrf":      sess.csrf,
		"submitUrl": fmt.Sprintf("http://127.0.0.1:%d/%s/login/submit", h.port, h.secret),
	})
}

func (h *loopbackHTTP) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"sessionId"`
		CSRF      string `json:"csrf"`
		Username  string `json:"username"`
		Password  string `json:"password"`
		Code      string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeLoopbackJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": "invalid request body"})
		return
	}
	sess := h.activeSession(strings.TrimSpace(body.SessionID))
	if sess == nil {
		writeLoopbackJSON(w, http.StatusGone, map[string]any{"status": "error", "message": "会话已过期 / Session expired"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.CSRF), []byte(sess.csrf)) != 1 {
		writeLoopbackJSON(w, http.StatusForbidden, map[string]any{"status": "error", "message": "安全校验失败 / Invalid CSRF token"})
		return
	}
	username := strings.TrimSpace(body.Username)
	if username == "" || body.Password == "" {
		writeLoopbackJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": "请输入 Apple ID 和密码 / Enter Apple ID and password"})
		return
	}

	reply, ep, err := h.wrapper.login(r.Context(), username, body.Password, body.Code)
	if err != nil {
		writeLoopbackJSON(w, http.StatusBadGateway, map[string]any{"status": "error", "message": err.Error()})
		return
	}
	switch reply.Code {
	case 2:
		writeLoopbackJSON(w, http.StatusOK, map[string]any{
			"status":  "2fa",
			"message": "请输入设备收到的 6 位双重认证验证码 / Enter the 6-digit verification code sent to your device",
		})
		return
	case 0:
		acct := firstNonEmpty(reply.Data.LoginID, username)
		tok, lastErr := h.wrapper.loginToken(r.Context(), ep, acct)
		if lastErr != nil || tok.Token == "" {
			msg := "已登录但获取令牌失败 / Signed in, but fetching token failed"
			if lastErr != nil {
				msg += ": " + lastErr.Error()
			}
			writeLoopbackJSON(w, http.StatusBadGateway, map[string]any{"status": "error", "message": msg})
			return
		}
		h.mu.Lock()
		delete(h.sessions, sess.id)
		h.mu.Unlock()
		sess.finish(LoginOutcome{
			SignedIn: true,
			Token:    tok.Token,
			Region:   tok.Region,
			Account:  firstNonEmpty(tok.Account, acct),
			Instance: tok.Instance,
			Next:     tok.Next,
		})
		writeLoopbackJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"message": "登录成功，可以关闭此页面 / Signed in, you may close this tab",
		})
	default:
		msg := reply.Msg
		if msg == "" {
			msg = fmt.Sprintf("登录失败 (code %d) / Sign-in failed", reply.Code)
		}
		writeLoopbackJSON(w, http.StatusOK, map[string]any{"status": "error", "message": msg})
	}
}

func writeLoopbackJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
