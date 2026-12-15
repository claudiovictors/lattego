package latte

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// SessionConfig configures the cookie session middleware.
type SessionConfig struct {
	// Secret signs the cookie. Required.
	Secret string

	// CookieName defaults to "latte_session".
	CookieName string

	// MaxAge is how long the cookie stays valid (default 24h).
	MaxAge time.Duration

	// Path defaults to "/".
	Path string

	// Domain is the cookie domain. Empty means the current host.
	Domain string

	// Secure sets the Secure flag. Enable it behind HTTPS.
	Secure bool

	// SameSite defaults to Lax.
	SameSite http.SameSite
}

// Session is the per-request session bag. Values must be JSON-serializable.
// A Session is only valid until the handler returns.
type Session struct {
	data    map[string]any
	dirty   bool
	destroy bool
}

func newSession() *Session {
	return &Session{data: make(map[string]any, 4)}
}

// Get returns a session value, or nil.
func (s *Session) Get(key string) any {
	if s == nil || s.data == nil {
		return nil
	}
	return s.data[key]
}

// GetString returns a session value as a string. Non-strings are formatted.
func (s *Session) GetString(key string) string {
	v := s.Get(key)
	if v == nil {
		return ""
	}
	if str, ok := v.(string); ok {
		return str
	}
	return fmt.Sprint(v)
}

// Has reports whether key is present.
func (s *Session) Has(key string) bool {
	if s == nil || s.data == nil {
		return false
	}
	_, ok := s.data[key]
	return ok
}

// Set stores a value and marks the session to be saved.
func (s *Session) Set(key string, val any) {
	if s.data == nil {
		s.data = make(map[string]any, 4)
	}
	s.data[key] = val
	s.dirty = true
	s.destroy = false
}

// Delete removes a key and marks the session to be saved.
func (s *Session) Delete(key string) {
	if s.data == nil {
		return
	}
	delete(s.data, key)
	s.dirty = true
}

// Destroy drops the session and expires the cookie.
func (s *Session) Destroy() {
	s.data = map[string]any{}
	s.dirty = true
	s.destroy = true
}

type sessionPayload struct {
	Data map[string]any `json:"d"`
	Exp  int64          `json:"e"`
}

// UseSession loads a signed cookie session and saves it when the request changes it.
// Register it before SessionAuth or any handler that calls ctx.Session().
//
//	app.Use(latte.UseSession(latte.SessionConfig{Secret: app.Env("APP_KEY")}))
func UseSession(cfg SessionConfig) HandlerFunc {
	if strings.TrimSpace(cfg.Secret) == "" {
		panic("latte: Session secret is required")
	}
	if cfg.CookieName == "" {
		cfg.CookieName = "latte_session"
	}
	if cfg.Path == "" {
		cfg.Path = "/"
	}
	if cfg.MaxAge <= 0 {
		cfg.MaxAge = 24 * time.Hour
	}
	if cfg.SameSite == 0 {
		cfg.SameSite = http.SameSiteLaxMode
	}

	return func(ctx *Ctx) error {
		ctx.session = loadSession(ctx.Cookie(cfg.CookieName), cfg)
		sw := &sessionWriter{
			ResponseWriter: ctx.w,
			save:           func() { saveSession(ctx, cfg) },
		}
		ctx.w = sw
		err := ctx.Next()
		sw.flush()
		return err
	}
}

// SessionAuth rejects the request with 401 unless the session contains key
// (default "user_id"). Use it after Session.
func SessionAuth(key ...string) HandlerFunc {
	k := "user_id"
	if len(key) > 0 && key[0] != "" {
		k = key[0]
	}
	return func(ctx *Ctx) error {
		if ctx.Session().GetString(k) == "" {
			ctx.Abort()
			return ctx.Status(http.StatusUnauthorized).JSON(Map{"error": "unauthorized"})
		}
		return ctx.Next()
	}
}

func loadSession(token string, cfg SessionConfig) *Session {
	sess := newSession()
	if token == "" {
		return sess
	}
	raw, ok := openSigned(cfg.Secret, token)
	if !ok {
		return sess
	}
	var payload sessionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return sess
	}
	if payload.Exp > 0 && time.Now().Unix() >= payload.Exp {
		return sess
	}
	if payload.Data != nil {
		sess.data = payload.Data
	}
	return sess
}

func saveSession(ctx *Ctx, cfg SessionConfig) {
	sess := ctx.session
	if sess == nil || !sess.dirty || ctx.w == nil {
		return
	}

	cookie := &http.Cookie{
		Name:     cfg.CookieName,
		Path:     cfg.Path,
		Domain:   cfg.Domain,
		Secure:   cfg.Secure,
		HttpOnly: true,
		SameSite: cfg.SameSite,
	}
	if sess.destroy {
		cookie.Value = ""
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0)
		http.SetCookie(ctx.w, cookie)
		sess.dirty = false
		return
	}

	payload := sessionPayload{
		Data: sess.data,
		Exp:  time.Now().Add(cfg.MaxAge).Unix(),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	cookie.Value = sealSigned(cfg.Secret, raw)
	cookie.MaxAge = int(cfg.MaxAge.Seconds())
	cookie.Expires = time.Now().Add(cfg.MaxAge)
	http.SetCookie(ctx.w, cookie)
	sess.dirty = false
}

// sessionWriter writes the session cookie before the status line is sent.
type sessionWriter struct {
	http.ResponseWriter
	save func()
	done bool
}

func (w *sessionWriter) WriteHeader(code int) {
	w.flush()
	w.ResponseWriter.WriteHeader(code)
}

func (w *sessionWriter) Write(b []byte) (int, error) {
	w.flush()
	return w.ResponseWriter.Write(b)
}

func (w *sessionWriter) Flush() {
	w.flush()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *sessionWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *sessionWriter) flush() {
	if w.done {
		return
	}
	w.done = true
	if w.save != nil {
		w.save()
	}
}

func sealSigned(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func openSigned(secret, token string) ([]byte, bool) {
	encoded, sigEncoded, ok := strings.Cut(token, ".")
	if !ok {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigEncoded)
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, false
	}
	return payload, true
}
