package latte

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// --- Logger ---

// LoggerConfig configures the Logger middleware.
type LoggerConfig struct {
	// Output receives the log lines (defaults to os.Stdout).
	Output io.Writer

	// Skip returns true for requests that should not be logged (e.g. health checks).
	Skip func(*Ctx) bool
}

// Logger logs method, path, status, latency and client IP for every request.
//
// Lines are built without fmt and written by a background goroutine through a
// buffered writer, so requests never wait on terminal or disk I/O. Under load
// many lines are batched into one write; when traffic stops, the buffer is
// flushed immediately.
func Logger(cfg ...LoggerConfig) HandlerFunc {
	var out io.Writer = os.Stdout
	var skip func(*Ctx) bool
	if len(cfg) > 0 {
		if cfg[0].Output != nil {
			out = cfg[0].Output
		}
		skip = cfg[0].Skip
	}
	aw := newAsyncWriter(out)

	return func(ctx *Ctx) error {
		start := time.Now()
		err := ctx.Next()
		if skip != nil && skip(ctx) {
			return err
		}
		latency := time.Since(start)

		bp := aw.get()
		b := (*bp)[:0]
		b = start.AppendFormat(b, "2006/01/02 15:04:05")
		b = append(b, " [latte] "...)
		b = append(b, ctx.Method()...)
		b = append(b, ' ')
		b = append(b, ctx.Path()...)
		b = append(b, " -> "...)
		b = strconv.AppendInt(b, int64(ctx.StatusCode()), 10)
		b = append(b, " ("...)
		b = strconv.AppendFloat(b, float64(latency.Microseconds())/1000, 'f', 3, 64)
		b = append(b, "ms) ip="...)
		b = append(b, ctx.IP()...)
		b = append(b, '\n')
		*bp = b
		aw.ch <- bp
		return err
	}
}

// asyncWriter moves log I/O off the request path.
type asyncWriter struct {
	ch   chan *[]byte
	pool sync.Pool
}

func newAsyncWriter(out io.Writer) *asyncWriter {
	aw := &asyncWriter{ch: make(chan *[]byte, 4096)}
	aw.pool.New = func() any {
		b := make([]byte, 0, 160)
		return &b
	}
	go aw.loop(out)
	return aw
}

func (aw *asyncWriter) get() *[]byte {
	return aw.pool.Get().(*[]byte)
}

func (aw *asyncWriter) loop(out io.Writer) {
	bw := bufio.NewWriterSize(out, 32<<10)
	for bp := range aw.ch {
		_, _ = bw.Write(*bp)
		if cap(*bp) <= 1024 {
			aw.pool.Put(bp)
		}
		// Queue empty: flush now. Under load the buffer batches many lines per write.
		if len(aw.ch) == 0 {
			_ = bw.Flush()
		}
	}
	_ = bw.Flush()
}

// --- Recover ---

// Recover catches panics in downstream handlers and returns a 500 response instead of crashing.
// Without a custom onPanic callback, the panic value and stack trace are logged.
func Recover(onPanic ...func(*Ctx, any)) HandlerFunc {
	return func(ctx *Ctx) error {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			// http.ErrAbortHandler is the standard way to abort a response; let net/http handle it.
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(rec)
			}
			ctx.Abort()
			if len(onPanic) > 0 && onPanic[0] != nil {
				onPanic[0](ctx, rec)
				return
			}
			log.Printf("[latte] panic recovered on %s %s: %v\n%s", ctx.Method(), ctx.Path(), rec, debug.Stack())
			if !ctx.wroteHeader {
				msg := "internal server error"
				if ctx.app.config.Debug {
					msg = fmt.Sprint(rec)
				}
				_ = ctx.Status(http.StatusInternalServerError).JSON(Map{
					"error": msg,
				})
			}
		}()
		return ctx.Next()
	}
}

// --- CORS ---

// CORSConfig configures Cross-Origin Resource Sharing behavior.
type CORSConfig struct {
	// AllowOrigins is "*" or a comma-separated list of allowed origins.
	AllowOrigins     string
	AllowMethods     string
	AllowHeaders     string
	ExposeHeaders    string
	AllowCredentials bool
	// MaxAge is how long (seconds) browsers may cache preflight results.
	MaxAge int
}

// CORS enables Cross-Origin Resource Sharing with sensible defaults.
// OPTIONS preflight requests are answered with 204 and the chain stops there.
//
// Header values are prepared once, so each request only assigns into the header map.
func CORS(cfg ...CORSConfig) HandlerFunc {
	c := CORSConfig{
		AllowOrigins: "*",
		AllowMethods: "GET, POST, PUT, PATCH, DELETE, OPTIONS, HEAD",
		AllowHeaders: "Origin, Content-Type, Accept, Authorization, X-Requested-With",
		MaxAge:       86400,
	}
	if len(cfg) > 0 {
		custom := cfg[0]
		if custom.AllowOrigins != "" {
			c.AllowOrigins = custom.AllowOrigins
		}
		if custom.AllowMethods != "" {
			c.AllowMethods = custom.AllowMethods
		}
		if custom.AllowHeaders != "" {
			c.AllowHeaders = custom.AllowHeaders
		}
		if custom.ExposeHeaders != "" {
			c.ExposeHeaders = custom.ExposeHeaders
		}
		if custom.MaxAge > 0 {
			c.MaxAge = custom.MaxAge
		}
		c.AllowCredentials = custom.AllowCredentials
	}

	allowAll := strings.TrimSpace(c.AllowOrigins) == "*"
	allowed := make(map[string]struct{})
	if !allowAll {
		for _, o := range strings.Split(c.AllowOrigins, ",") {
			if o = strings.TrimSpace(o); o != "" {
				allowed[o] = struct{}{}
			}
		}
	}

	// Pre-built, read-only header values.
	starVal := []string{"*"}
	methodsVal := []string{c.AllowMethods}
	headersVal := []string{c.AllowHeaders}
	exposeVal := []string{c.ExposeHeaders}
	credVal := []string{"true"}
	maxAgeVal := []string{strconv.Itoa(c.MaxAge)}

	return func(ctx *Ctx) error {
		h := ctx.w.Header()
		origin := ctx.Header("Origin")

		switch {
		case allowAll && !c.AllowCredentials:
			h["Access-Control-Allow-Origin"] = starVal
		case origin != "" && allowAll:
			// Credentials cannot be combined with "*", so reflect the origin.
			h["Access-Control-Allow-Origin"] = []string{origin}
			h.Add("Vary", "Origin")
		default:
			if _, ok := allowed[origin]; ok && origin != "" {
				h["Access-Control-Allow-Origin"] = []string{origin}
			}
			h.Add("Vary", "Origin") // response depends on Origin, even when rejected
		}

		h["Access-Control-Allow-Methods"] = methodsVal
		h["Access-Control-Allow-Headers"] = headersVal
		if c.ExposeHeaders != "" {
			h["Access-Control-Expose-Headers"] = exposeVal
		}
		if c.AllowCredentials {
			h["Access-Control-Allow-Credentials"] = credVal
		}
		if c.MaxAge > 0 {
			h["Access-Control-Max-Age"] = maxAgeVal
		}

		if ctx.Method() == http.MethodOptions {
			ctx.Abort()
			return ctx.SendStatus(http.StatusNoContent)
		}
		return ctx.Next()
	}
}

// --- RequestID ---

// RequestID attaches a request ID header (default X-Request-ID) and stores it in locals as "request_id".
// An incoming ID is kept; otherwise a fast "<random-prefix>-<counter>" ID is generated.
func RequestID(headerName ...string) HandlerFunc {
	hdr := "X-Request-ID"
	if len(headerName) > 0 && headerName[0] != "" {
		hdr = headerName[0]
	}
	hdr = http.CanonicalHeaderKey(hdr) // required because the header map is written directly

	var prefixBytes [4]byte
	_, _ = rand.Read(prefixBytes[:])
	prefix := hex.EncodeToString(prefixBytes[:]) + "-"
	var seq atomic.Uint64

	return func(ctx *Ctx) error {
		id := ctx.Header(hdr)
		if id == "" || len(id) > 128 {
			id = prefix + strconv.FormatUint(seq.Add(1), 10)
		}
		ctx.Set("request_id", id)
		ctx.w.Header()[hdr] = []string{id}
		return ctx.Next()
	}
}

// --- SecureHeaders ---

// SecureHeaders adds standard security headers to every response.
func SecureHeaders() HandlerFunc {
	nosniff := []string{"nosniff"}
	deny := []string{"DENY"}
	xss := []string{"1; mode=block"}
	referrer := []string{"strict-origin-when-cross-origin"}

	return func(ctx *Ctx) error {
		h := ctx.w.Header()
		h["X-Content-Type-Options"] = nosniff
		h["X-Frame-Options"] = deny
		h["X-Xss-Protection"] = xss
		h["Referrer-Policy"] = referrer
		return ctx.Next()
	}
}

// --- BasicAuth ---

// BasicAuth protects routes with HTTP Basic Authentication.
// Use ConstantTimeEquals inside validator to compare passwords safely.
// On success the username is stored in locals as "username".
func BasicAuth(validator func(username, password string) bool, realm ...string) HandlerFunc {
	r := "Restricted"
	if len(realm) > 0 && realm[0] != "" {
		r = realm[0]
	}
	challenge := `Basic realm="` + strings.ReplaceAll(r, `"`, `\"`) + `"`

	return func(ctx *Ctx) error {
		const prefix = "Basic "
		auth := ctx.Header("Authorization")
		if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
			ctx.SetHeader("WWW-Authenticate", challenge)
			ctx.AbortWithJSON(http.StatusUnauthorized, Map{"error": "unauthorized"})
			return nil
		}
		decoded, err := base64.StdEncoding.DecodeString(auth[len(prefix):])
		if err != nil {
			ctx.SetHeader("WWW-Authenticate", challenge)
			ctx.AbortWithJSON(http.StatusUnauthorized, Map{"error": "invalid authorization header"})
			return nil
		}
		user, pass, ok := strings.Cut(string(decoded), ":")
		if !ok || validator == nil || !validator(user, pass) {
			ctx.SetHeader("WWW-Authenticate", challenge)
			ctx.AbortWithJSON(http.StatusUnauthorized, Map{"error": "invalid credentials"})
			return nil
		}
		ctx.Set("username", user)
		return ctx.Next()
	}
}

// ConstantTimeEquals compares two strings in constant time to prevent timing attacks.
func ConstantTimeEquals(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// --- WebhookHMAC ---

// WebhookHMAC validates incoming webhook payloads signed with HMAC-SHA256.
// Accepts signatures formatted as "sha256=<hex>" or raw "<hex>" (default header X-Hub-Signature-256).
// The body stays cached, so handlers can still read it with ctx.Body().
func WebhookHMAC(secret string, headerName ...string) HandlerFunc {
	hdr := "X-Hub-Signature-256"
	if len(headerName) > 0 && headerName[0] != "" {
		hdr = headerName[0]
	}
	secretBytes := []byte(secret)

	return func(ctx *Ctx) error {
		sig := strings.TrimSpace(ctx.Header(hdr))
		if sig == "" {
			ctx.AbortWithJSON(http.StatusUnauthorized, Map{"error": "missing webhook signature"})
			return nil
		}
		gotMAC, err := hex.DecodeString(strings.TrimPrefix(sig, "sha256="))
		if err != nil {
			ctx.AbortWithJSON(http.StatusUnauthorized, Map{"error": "malformed webhook signature"})
			return nil
		}

		body, err := ctx.BodyE()
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				ctx.AbortWithJSON(http.StatusRequestEntityTooLarge, Map{"error": "payload too large"})
				return nil
			}
			ctx.AbortWithJSON(http.StatusBadRequest, Map{"error": "could not read body"})
			return nil
		}

		mac := hmac.New(sha256.New, secretBytes)
		mac.Write(body)
		if !hmac.Equal(gotMAC, mac.Sum(nil)) {
			ctx.AbortWithJSON(http.StatusUnauthorized, Map{"error": "invalid webhook signature"})
			return nil
		}
		return ctx.Next()
	}
}

// --- RateLimit ---

// RateLimit allows each client IP at most maxRequests per window (fixed window).
// Expired entries are pruned at most once per window, so memory stays bounded
// without scanning the whole map on every request.
//
// The client IP comes from Ctx.IP; behind a reverse proxy enable
// Config.TrustProxyHeaders, otherwise all clients share the proxy's IP.
func RateLimit(maxRequests int, window time.Duration) HandlerFunc {
	if maxRequests <= 0 {
		maxRequests = 60
	}
	if window <= 0 {
		window = time.Minute
	}

	type bucket struct {
		count int
		reset time.Time
	}

	var (
		mu        sync.Mutex
		clients   = make(map[string]*bucket, 256)
		lastPrune = time.Now()
	)

	return func(ctx *Ctx) error {
		ip := ctx.IP()
		now := time.Now()

		mu.Lock()
		if now.Sub(lastPrune) >= window {
			for k, b := range clients {
				if now.After(b.reset) {
					delete(clients, k)
				}
			}
			lastPrune = now
		}

		b, ok := clients[ip]
		if !ok || now.After(b.reset) {
			if !ok {
				b = &bucket{}
				clients[ip] = b
			}
			b.count = 1
			b.reset = now.Add(window)
			mu.Unlock()
			return ctx.Next()
		}

		if b.count >= maxRequests {
			retryAfter := int(b.reset.Sub(now).Seconds())
			mu.Unlock()
			if retryAfter < 1 {
				retryAfter = 1
			}
			ctx.SetHeader("Retry-After", strconv.Itoa(retryAfter))
			ctx.AbortWithJSON(http.StatusTooManyRequests, Map{"error": "rate limit exceeded"})
			return nil
		}

		b.count++
		mu.Unlock()
		return ctx.Next()
	}
}
