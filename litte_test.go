package latte_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	latte "github.com/claudiovictors/lattego"
)

// --- helpers ---

// do sends a request through the app and returns the recorder.
func do(app *latte.App, method, path string, body io.Reader, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	return rec
}

// quietLogs hides the standard logger output (e.g. expected panic stack traces) for one test.
func quietLogs(t *testing.T) {
	t.Helper()
	prev := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(prev) })
}

// expectPanic fails the test unless fn panics with a message containing want.
func expectPanic(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() {
		rec := recover()
		if rec == nil {
			t.Fatalf("expected panic containing %q, got none", want)
		}
		if msg := fmt.Sprint(rec); !strings.Contains(msg, want) {
			t.Fatalf("panic = %q, want substring %q", msg, want)
		}
	}()
	fn()
}

func newApp() *latte.App {
	return latte.New(latte.Config{DisableBanner: true})
}

// --- routing ---

func TestRoutingAndParams(t *testing.T) {
	app := newApp()

	app.GET("/", func(ctx *latte.Ctx) error {
		_ = ctx.JSON(http.StatusOK, latte.Map{"ok": true})
		return nil
	})
	app.GET("/users/me", func(ctx *latte.Ctx) error {
		_ = ctx.JSON(latte.Map{"route": "static-me"})
		return nil
	})
	app.GET("/users/:id", func(ctx *latte.Ctx) error {
		id := ctx.ParamInt("id")
		if id <= 0 {
			_ = ctx.Status(404).Map(latte.Map{"message": "user not found"})
			return nil
		}
		_ = ctx.JSON(latte.Map{"id": id, "raw": ctx.Param("id")})
		return nil
	})
	app.GET("/users/:id/score/:val", func(ctx *latte.Ctx) error {
		_ = ctx.JSON(latte.Map{
			"id":    ctx.ParamInt("id"),
			"score": ctx.ParamFloat("val"),
		})
		return nil
	})

	// Backtracking: /users/admin/dashboard vs /users/:id/edit
	app.GET("/users/admin/dashboard", func(ctx *latte.Ctx) error {
		_ = ctx.Send("admin-dashboard")
		return nil
	})
	app.GET("/users/:id/edit", func(ctx *latte.Ctx) error {
		_ = ctx.Send("edit-" + ctx.Param("id"))
		return nil
	})

	app.GET("/files/*filepath", func(ctx *latte.Ctx) error {
		_ = ctx.Text(ctx.Param("filepath"))
		return nil
	})

	cases := []struct {
		path   string
		status int
		want   string
	}{
		{"/", 200, `{"ok":true}`},
		{"/users/me", 200, `{"route":"static-me"}`},
		{"/users/42", 200, `"id":42`},
		{"/users/42/", 200, `"id":42`}, // trailing slash is normalized
		{"/users/abc", 404, `"message":"user not found"`},
		{"/users/7/score/9.5", 200, `"score":9.5`},
		{"/users/admin/dashboard", 200, `admin-dashboard`},
		{"/users/admin/edit", 200, `edit-admin`},
		{"/files/css/app.css", 200, `css/app.css`},
		{"/nope", 404, `"error":"route not found"`},
	}

	for _, tc := range cases {
		rec := do(app, http.MethodGet, tc.path, nil)
		if rec.Code != tc.status {
			t.Fatalf("GET %s: status = %d, want %d (body: %s)", tc.path, rec.Code, tc.status, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("GET %s: body = %q, want substring %q", tc.path, rec.Body.String(), tc.want)
		}
	}
}

func TestStrictRouting(t *testing.T) {
	app := latte.New(latte.Config{DisableBanner: true, StrictRouting: true})
	app.GET("/users", func(ctx *latte.Ctx) error { _ = ctx.Text("users"); return nil })

	if rec := do(app, http.MethodGet, "/users", nil); rec.Code != 200 {
		t.Fatalf("/users: got %d", rec.Code)
	}
	if rec := do(app, http.MethodGet, "/users/", nil); rec.Code != 404 {
		t.Fatalf("/users/ with StrictRouting: got %d, want 404", rec.Code)
	}
}

func TestManyParamsBeyondInlineLimit(t *testing.T) {
	app := newApp()

	// 18 params: the last two go to the overflow slice instead of the inline array.
	var pattern, path strings.Builder
	for i := 1; i <= 18; i++ {
		fmt.Fprintf(&pattern, "/:p%d", i)
		fmt.Fprintf(&path, "/v%d", i)
	}
	app.GET(pattern.String(), func(ctx *latte.Ctx) error {
		_ = ctx.Text(ctx.Param("p1") + "," + ctx.Param("p17") + "," + ctx.Param("p18"))
		return nil
	})

	rec := do(app, http.MethodGet, path.String(), nil)
	if rec.Body.String() != "v1,v17,v18" {
		t.Fatalf("overflow params: got %q", rec.Body.String())
	}
}

func TestRouteConflictsPanic(t *testing.T) {
	h := func(ctx *latte.Ctx) error { return nil }

	expectPanic(t, "duplicate route", func() {
		app := newApp()
		app.GET("/users/:id", h)
		app.GET("/users/:id", h)
	})

	expectPanic(t, "uses param :name", func() {
		app := newApp()
		app.GET("/users/:id", h)
		app.GET("/users/:name/posts", h)
	})

	// Same path under different methods is fine.
	app := newApp()
	app.GET("/items", h)
	app.POST("/items", h)
}

func TestRoutesInfo(t *testing.T) {
	app := newApp()
	app.GET("/a", func(ctx *latte.Ctx) error { return nil }).Name("route-a")
	app.POST("/b", func(ctx *latte.Ctx) error { return nil })

	routes := app.Routes()
	if len(routes) != 2 {
		t.Fatalf("Routes() len = %d, want 2", len(routes))
	}
	if routes[0].Method != "GET" || routes[0].Pattern != "/a" || routes[0].Name != "route-a" {
		t.Fatalf("unexpected route info: %+v", routes[0])
	}
}

// --- methods & webhooks ---

func TestHTTPMethodsAndWebhook(t *testing.T) {
	app := newApp()

	app.POST("/items", func(ctx *latte.Ctx) error { _ = ctx.Send(201, "POST"); return nil })
	app.PUT("/items", func(ctx *latte.Ctx) error { _ = ctx.Send("PUT"); return nil })
	app.DELETE("/items", func(ctx *latte.Ctx) error { _ = ctx.Send("DELETE"); return nil })
	app.PATCH("/items", func(ctx *latte.Ctx) error { _ = ctx.Send("PATCH"); return nil })
	app.OPTIONS("/items", func(ctx *latte.Ctx) error { _ = ctx.Send("OPTIONS"); return nil })
	app.HEAD("/items", func(ctx *latte.Ctx) error { _ = ctx.SendStatus(204); return nil })
	app.ANY("/ping", func(ctx *latte.Ctx) error { _ = ctx.Text(ctx.Method()); return nil })

	secret := "super-secret"
	app.With(latte.WebhookHMAC(secret)).WEBHOOK("/hooks/stripe", func(ctx *latte.Ctx) error {
		_ = ctx.JSON(latte.Map{"received": ctx.BodyString()})
		return nil
	})

	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH", "OPTIONS"} {
		if rec := do(app, m, "/items", nil); rec.Body.String() != m {
			t.Fatalf("%s /items: got %q", m, rec.Body.String())
		}
	}
	if rec := do(app, http.MethodHead, "/items", nil); rec.Code != 204 {
		t.Fatalf("HEAD /items: got %d, want 204", rec.Code)
	}

	for _, m := range []string{"GET", "POST", "PATCH"} {
		if rec := do(app, m, "/ping", nil); rec.Body.String() != m {
			t.Fatalf("%s /ping: got %q", m, rec.Body.String())
		}
	}

	payload := []byte(`{"event":"invoice.paid"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if rec := do(app, http.MethodPost, "/hooks/stripe", bytes.NewReader(payload)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without signature, got %d", rec.Code)
	}
	if rec := do(app, http.MethodPost, "/hooks/stripe", bytes.NewReader(payload),
		"X-Hub-Signature-256", "sha256=deadbeef"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong signature, got %d", rec.Code)
	}

	rec := do(app, http.MethodPost, "/hooks/stripe", bytes.NewReader(payload), "X-Hub-Signature-256", sig)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid HMAC, got %d (%s)", rec.Code, rec.Body.String())
	}
	// The handler can still read the body after the middleware consumed it.
	if !strings.Contains(rec.Body.String(), `invoice.paid`) {
		t.Fatalf("webhook body not available to handler: %s", rec.Body.String())
	}
}

// --- middleware ---

func TestMiddlewarePatterns(t *testing.T) {
	app := newApp()

	var order []string
	app.Use(func(ctx *latte.Ctx) error {
		order = append(order, "global-before")
		if err := ctx.Next(); err != nil {
			return err
		}
		order = append(order, "global-after")
		return nil
	})

	auth := func(ctx *latte.Ctx) error {
		if ctx.Header("Authorization") != "Bearer ok" {
			ctx.AbortWithJSON(http.StatusUnauthorized, latte.Map{"error": "unauthorized"})
			return nil
		}
		order = append(order, "auth")
		ctx.Set("user", "claudio")
		ctx.Next()
		return nil
	}

	// Pattern 1: app.With(mw).GET(...)
	app.With(auth).GET("/dashboard", func(ctx *latte.Ctx) error {
		order = append(order, "dashboard")
		_ = ctx.JSON(latte.Map{"user": ctx.GetString("user")})
		return nil
	})

	// Pattern 2: route.Use(mw)
	app.GET("/profile", func(ctx *latte.Ctx) error {
		_ = ctx.Text(ctx.GetString("user"))
		return nil
	}).Use(auth)

	// Pattern 3: Group
	api := app.Group("/api", auth)
	api.GET("/me", func(ctx *latte.Ctx) error {
		_ = ctx.Text("api:" + ctx.GetString("user"))
		return nil
	})

	if rec := do(app, http.MethodGet, "/dashboard", nil); rec.Code != 401 {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	order = nil
	rec := do(app, http.MethodGet, "/dashboard", nil, "Authorization", "Bearer ok")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"user":"claudio"`) {
		t.Fatalf("unexpected /dashboard response: %d %s", rec.Code, rec.Body.String())
	}
	if got, want := strings.Join(order, ","), "global-before,auth,dashboard,global-after"; got != want {
		t.Fatalf("middleware order = %s, want %s", got, want)
	}

	for _, tc := range []struct{ path, want string }{
		{"/profile", "claudio"},
		{"/api/me", "api:claudio"},
	} {
		rec := do(app, http.MethodGet, tc.path, nil, "Authorization", "Bearer ok")
		if rec.Code != 200 || rec.Body.String() != tc.want {
			t.Fatalf("%s: got %d %q, want %q", tc.path, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestLateMiddlewareAppliesToExistingRoutes(t *testing.T) {
	app := newApp()
	app.GET("/x", func(ctx *latte.Ctx) error { _ = ctx.Text("x"); return nil })

	// Warm the cached chain, then add middleware: the cache must be rebuilt.
	_ = do(app, http.MethodGet, "/x", nil)
	app.Use(func(ctx *latte.Ctx) error {
		ctx.SetHeader("X-Late", "1")
		return ctx.Next()
	})

	if rec := do(app, http.MethodGet, "/x", nil); rec.Header().Get("X-Late") != "1" {
		t.Fatal("middleware added after the first request was not applied")
	}
	if rec := do(app, http.MethodGet, "/missing", nil); rec.Header().Get("X-Late") != "1" || rec.Code != 404 {
		t.Fatal("global middleware must also run for 404 responses")
	}
}

func TestCustomNotFound(t *testing.T) {
	app := newApp()
	app.NotFound(func(ctx *latte.Ctx) error {
		_ = ctx.Status(404).Text("custom 404")
		return nil
	})
	if rec := do(app, http.MethodGet, "/nothing", nil); rec.Code != 404 || rec.Body.String() != "custom 404" {
		t.Fatalf("custom 404: got %d %q", rec.Code, rec.Body.String())
	}
}

func TestBuiltinMiddlewares(t *testing.T) {
	quietLogs(t) // the /panic route logs a stack trace on purpose

	app := newApp()
	app.Use(
		latte.Recover(),
		latte.RequestID(),
		latte.SecureHeaders(),
		latte.CORS(),
	)

	app.GET("/panic", func(ctx *latte.Ctx) error {
		panic("boom")
	})
	app.With(latte.RateLimit(2, time.Minute)).GET("/limited", func(ctx *latte.Ctx) error {
		_ = ctx.Text("ok")
		return nil
	})

	// Recover + headers
	rec := do(app, http.MethodGet, "/panic", nil)
	if rec.Code != 500 || rec.Header().Get("X-Request-ID") == "" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("recover/headers failed: code=%d headers=%v", rec.Code, rec.Header())
	}

	// RequestID keeps an incoming ID
	if rec := do(app, http.MethodGet, "/limited", nil, "X-Request-ID", "abc-123"); rec.Header().Get("X-Request-ID") != "abc-123" {
		t.Fatalf("RequestID did not propagate incoming id: %q", rec.Header().Get("X-Request-ID"))
	}

	// RateLimit (new client IP, since the request above used 192.0.2.1)
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest(http.MethodGet, "/limited", nil)
		r.RemoteAddr = "10.0.0.1:1234"
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if i < 2 && w.Code != 200 {
			t.Fatalf("request %d expected 200, got %d", i, w.Code)
		}
		if i == 2 && (w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "") {
			t.Fatalf("request 3 expected 429 with Retry-After, got %d", w.Code)
		}
	}
}

func TestCORS(t *testing.T) {
	app := newApp()
	app.Use(latte.CORS(latte.CORSConfig{
		AllowOrigins:     "https://app.example.com, https://admin.example.com",
		AllowCredentials: true,
	}))
	app.GET("/data", func(ctx *latte.Ctx) error { _ = ctx.Text("data"); return nil })

	// Allowed origin is reflected
	rec := do(app, http.MethodGet, "/data", nil, "Origin", "https://admin.example.com")
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://admin.example.com" ||
		rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("allowed origin not reflected: %v", rec.Header())
	}

	// Unknown origin gets no Allow-Origin header
	rec = do(app, http.MethodGet, "/data", nil, "Origin", "https://evil.example.com")
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unknown origin must not be allowed: %v", rec.Header())
	}

	// Preflight is answered with 204, even without an OPTIONS route
	rec = do(app, http.MethodOptions, "/data", nil, "Origin", "https://app.example.com")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight: got %d, want 204", rec.Code)
	}
}

func TestBasicAuth(t *testing.T) {
	app := newApp()
	app.With(latte.BasicAuth(func(user, pass string) bool {
		return user == "admin" && latte.ConstantTimeEquals(pass, "secret")
	})).GET("/admin", func(ctx *latte.Ctx) error {
		_ = ctx.Text("hi " + ctx.GetString("username"))
		return nil
	})

	if rec := do(app, http.MethodGet, "/admin", nil); rec.Code != 401 || rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("missing credentials: got %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.SetBasicAuth("admin", "secret")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "hi admin" {
		t.Fatalf("valid credentials: got %d %q", rec.Code, rec.Body.String())
	}
}

func TestLogger(t *testing.T) {
	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	out := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})

	app := newApp()
	app.Use(latte.Logger(latte.LoggerConfig{
		Output: out,
		Skip:   func(ctx *latte.Ctx) bool { return ctx.Path() == "/health" },
	}))
	app.GET("/hello", func(ctx *latte.Ctx) error { _ = ctx.Status(201).Text("hi"); return nil })
	app.GET("/health", func(ctx *latte.Ctx) error { _ = ctx.Text("ok"); return nil })

	_ = do(app, http.MethodGet, "/hello", nil)
	_ = do(app, http.MethodGet, "/health", nil)

	// The logger writes asynchronously, so wait briefly for the line.
	deadline := time.Now().Add(time.Second)
	for {
		mu.Lock()
		got := buf.String()
		mu.Unlock()
		if strings.Contains(got, "GET /hello -> 201") {
			if strings.Contains(got, "/health") {
				t.Fatalf("Skip was ignored: %q", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("log line not written: %q", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// --- request context ---

func TestClientIP(t *testing.T) {
	handler := func(ctx *latte.Ctx) error { _ = ctx.Text(ctx.IP()); return nil }

	// Default: proxy headers are ignored, so clients cannot spoof their IP.
	plain := newApp()
	plain.GET("/ip", handler)
	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = "10.1.1.1:5555"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec := httptest.NewRecorder()
	plain.ServeHTTP(rec, req)
	if rec.Body.String() != "10.1.1.1" {
		t.Fatalf("default IP: got %q, want 10.1.1.1", rec.Body.String())
	}

	// Behind a trusted proxy: the left-most X-Forwarded-For entry wins.
	proxied := latte.New(latte.Config{DisableBanner: true, TrustProxyHeaders: true})
	proxied.GET("/ip", handler)
	req = httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 10.0.0.1")
	rec = httptest.NewRecorder()
	proxied.ServeHTTP(rec, req)
	if rec.Body.String() != "1.2.3.4" {
		t.Fatalf("proxied IP: got %q, want 1.2.3.4", rec.Body.String())
	}
}

func TestQueryHelpers(t *testing.T) {
	app := newApp()
	app.GET("/search", func(ctx *latte.Ctx) error {
		_ = ctx.JSON(latte.Map{
			"q":      ctx.Query("q"),
			"page":   ctx.QueryInt("page", 1),
			"active": ctx.QueryBool("active"),
			"sort":   ctx.Query("sort", "asc"),
		})
		return nil
	})

	rec := do(app, http.MethodGet, "/search?q=latte&page=3&active=true", nil)
	for _, want := range []string{`"q":"latte"`, `"page":3`, `"active":true`, `"sort":"asc"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("query helpers: body %s missing %s", rec.Body.String(), want)
		}
	}
}

func TestBodyLimit(t *testing.T) {
	app := latte.New(latte.Config{DisableBanner: true, MaxBodyBytes: 16})
	app.POST("/echo", func(ctx *latte.Ctx) error {
		var v map[string]any
		if err := ctx.BindJSON(&v); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				_ = ctx.Status(http.StatusRequestEntityTooLarge).Text("too large")
				return nil
			}
			_ = ctx.Status(400).Text(err.Error())
			return nil
		}
		_ = ctx.JSON(v)
		return nil
	})

	if rec := do(app, http.MethodPost, "/echo", strings.NewReader(`{"a":1}`)); rec.Code != 200 {
		t.Fatalf("small body: got %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(app, http.MethodPost, "/echo", strings.NewReader(`{"name":"a very long value"}`)); rec.Code != 413 {
		t.Fatalf("large body: got %d %s, want 413", rec.Code, rec.Body.String())
	}
}

func TestMultipartFormUploadAndBind(t *testing.T) {
	tmpDir := t.TempDir()
	uploadDir := filepath.Join(tmpDir, "uploads")

	app := newApp()

	app.POST("/users", func(ctx *latte.Ctx) error {
		name := ctx.Form("name")
		age := ctx.FormInt("age")
		file := ctx.FormFile("avatar")
		if file == nil {
			_ = ctx.Status(400).Map(latte.Map{"error": "avatar required"})
			return nil
		}
		saved, err := ctx.Move(uploadDir, file)
		if err != nil {
			_ = ctx.Status(500).Map(latte.Map{"error": err.Error()})
			return nil
		}
		_ = ctx.JSON(201, latte.Map{
			"name":  name,
			"age":   age,
			"saved": filepath.Base(saved),
		})
		return nil
	})

	type createReq struct {
		Name string `json:"name" form:"name"`
		Age  int    `json:"age" form:"age"`
	}

	app.POST("/bind", func(ctx *latte.Ctx) error {
		var payload createReq
		if err := ctx.Bind(&payload); err != nil {
			_ = ctx.Status(400).Map(latte.Map{"error": err.Error()})
			return nil
		}
		_ = ctx.JSON(payload)
		return nil
	})

	// Multipart upload with a path-traversal filename: only the base name may be used.
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("name", "Maria")
	_ = writer.WriteField("age", "29")
	part, _ := writer.CreateFormFile("avatar", "../../evil/pic.png")
	_, _ = io.WriteString(part, "png-binary-data")
	_ = writer.Close()

	rec := do(app, http.MethodPost, "/users", &body, "Content-Type", writer.FormDataContentType())
	if rec.Code != 201 {
		t.Fatalf("POST /users: code=%d body=%s", rec.Code, rec.Body.String())
	}
	savedFile := filepath.Join(uploadDir, "pic.png")
	raw, err := os.ReadFile(savedFile)
	if err != nil || string(raw) != "png-binary-data" {
		t.Fatalf("uploaded file not saved safely at %s: err=%v", savedFile, err)
	}

	// Missing file
	var empty bytes.Buffer
	w2 := multipart.NewWriter(&empty)
	_ = w2.WriteField("name", "NoFile")
	_ = w2.Close()
	if rec := do(app, http.MethodPost, "/users", &empty, "Content-Type", w2.FormDataContentType()); rec.Code != 400 {
		t.Fatalf("missing avatar: got %d, want 400", rec.Code)
	}

	// JSON bind
	rec = do(app, http.MethodPost, "/bind", strings.NewReader(`{"name":"Ana","age":31}`), "Content-Type", "application/json")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"name":"Ana"`) {
		t.Fatalf("JSON bind failed: %d %s", rec.Code, rec.Body.String())
	}

	// Form bind
	form := url.Values{}
	form.Set("name", "Pedro")
	form.Set("age", "40")
	rec = do(app, http.MethodPost, "/bind", strings.NewReader(form.Encode()), "Content-Type", "application/x-www-form-urlencoded")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"age":40`) {
		t.Fatalf("Form bind failed: %d %s", rec.Code, rec.Body.String())
	}

	// Invalid form value
	form.Set("age", "forty")
	rec = do(app, http.MethodPost, "/bind", strings.NewReader(form.Encode()), "Content-Type", "application/x-www-form-urlencoded")
	if rec.Code != 400 {
		t.Fatalf("invalid form value: got %d, want 400", rec.Code)
	}
}

func TestResponseHelpers(t *testing.T) {
	app := newApp()
	app.GET("/html", func(ctx *latte.Ctx) error { _ = ctx.HTML("<b>hi</b>"); return nil })
	app.GET("/bytes", func(ctx *latte.Ctx) error { _ = ctx.Send([]byte{1, 2, 3}); return nil })
	app.GET("/custom-ct", func(ctx *latte.Ctx) error { _ = ctx.ContentType("text/csv").Text("a,b"); return nil })
	app.GET("/redirect", func(ctx *latte.Ctx) error { _ = ctx.Redirect("/html", http.StatusMovedPermanently); return nil })
	app.GET("/cookie", func(ctx *latte.Ctx) error {
		ctx.SetCookie(&http.Cookie{Name: "session", Value: "abc"})
		_ = ctx.Text(ctx.Cookie("theme"))
		return nil
	})

	cases := []struct {
		path, contentType string
		status            int
	}{
		{"/html", "text/html; charset=utf-8", 200},
		{"/bytes", "application/octet-stream", 200},
		{"/custom-ct", "text/csv", 200},
	}
	for _, tc := range cases {
		rec := do(app, http.MethodGet, tc.path, nil)
		if rec.Code != tc.status || rec.Header().Get("Content-Type") != tc.contentType {
			t.Fatalf("%s: got %d %q", tc.path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	if rec := do(app, http.MethodGet, "/redirect", nil); rec.Code != 301 || rec.Header().Get("Location") != "/html" {
		t.Fatalf("redirect: got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	rec := do(app, http.MethodGet, "/cookie", nil, "Cookie", "theme=dark")
	if rec.Body.String() != "dark" || !strings.Contains(rec.Header().Get("Set-Cookie"), "session=abc") {
		t.Fatalf("cookies: body=%q set-cookie=%q", rec.Body.String(), rec.Header().Get("Set-Cookie"))
	}
}

func TestDownloadUTF8Filename(t *testing.T) {
	tmp := t.TempDir()
	file := filepath.Join(tmp, "report.txt")
	_ = os.WriteFile(file, []byte("data"), 0o644)

	app := newApp()
	app.GET("/download", func(ctx *latte.Ctx) error { _ = ctx.Download(file, "relatório.txt"); return nil })

	rec := do(app, http.MethodGet, "/download", nil)
	cd := rec.Header().Get("Content-Disposition")
	if rec.Code != 200 || !strings.HasPrefix(cd, "attachment") || !strings.Contains(cd, "relat%C3%B3rio.txt") {
		t.Fatalf("download: code=%d disposition=%q", rec.Code, cd)
	}
}

// --- templates, static files & config ---

func TestTemplatesStaticAndConfig(t *testing.T) {
	tmp := t.TempDir()
	viewsDir := filepath.Join(tmp, "views")
	publicDir := filepath.Join(tmp, "public")
	_ = os.MkdirAll(viewsDir, 0o755)
	_ = os.MkdirAll(publicDir, 0o755)

	_ = os.WriteFile(filepath.Join(viewsDir, "index.html"), []byte(`<h1>{{upper .title}}</h1>`), 0o644)
	_ = os.WriteFile(filepath.Join(publicDir, "app.css"), []byte(`body { color: #111; }`), 0o644)

	envPath := filepath.Join(tmp, ".env")
	_ = os.WriteFile(envPath, []byte("APP_NAME=\"latte Web\"\nAPP_PORT=9090\nDEBUG=true # inline comment\n"), 0o644)

	tomlPath := filepath.Join(tmp, "config.toml")
	_ = os.WriteFile(tomlPath, []byte("[server]\nhost = \"127.0.0.1\"\nport = 8081\n"), 0o644)

	app := latte.New(latte.Config{
		View:          filepath.Join(viewsDir, "*.html"),
		Static:        publicDir,
		EnvFiles:      []string{envPath, tomlPath},
		DisableBanner: true,
	})

	app.GET("/", func(ctx *latte.Ctx) error {
		return ctx.Render("index", latte.Map{"title": ctx.Env("APP_NAME")})
	})
	app.GET("/missing-view", func(ctx *latte.Ctx) error {
		return ctx.Render("does-not-exist")
	})

	// Template render: the `upper` helper turns "latte Web" into "LATTE WEB".
	rec := do(app, http.MethodGet, "/", nil)
	if rec.Code != 200 || rec.Body.String() != "<h1>LATTE WEB</h1>" {
		t.Fatalf("template render failed: %d %q", rec.Code, rec.Body.String())
	}

	// Unknown template goes to the error handler (500)
	if rec := do(app, http.MethodGet, "/missing-view", nil); rec.Code != 500 {
		t.Fatalf("missing template: got %d, want 500", rec.Code)
	}

	// Static file
	rec = do(app, http.MethodGet, "/app.css", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "color: #111") {
		t.Fatalf("static serve failed: %d %q", rec.Code, rec.Body.String())
	}

	// Path traversal must not escape the static directory
	if rec := do(app, http.MethodGet, "/../.env", nil); rec.Code == 200 && strings.Contains(rec.Body.String(), "APP_NAME") {
		t.Fatal("static path traversal exposed .env")
	}

	// Config values
	if app.EnvInt("APP_PORT") != 9090 || !app.EnvBool("DEBUG") {
		t.Fatalf("dotenv parsing failed: port=%d debug=%v", app.EnvInt("APP_PORT"), app.EnvBool("DEBUG"))
	}
	if app.Env("server.host") != "127.0.0.1" || app.EnvInt("SERVER_PORT") != 8081 {
		t.Fatalf("toml parsing failed: host=%q port=%d", app.Env("server.host"), app.EnvInt("SERVER_PORT"))
	}
	if app.Env("NOT_SET_ANYWHERE", "fallback") != "fallback" {
		t.Fatal("Env default value not returned")
	}

	var tomlCfg struct {
		Server struct {
			Host string `toml:"host"`
			Port int    `toml:"port"`
		} `toml:"server"`
	}
	if err := app.BindConfig(&tomlCfg); err != nil || tomlCfg.Server.Port != 8081 {
		t.Fatalf("BindConfig failed: err=%v cfg=%+v", err, tomlCfg)
	}
}

func TestTemplateReload(t *testing.T) {
	viewsDir := t.TempDir()
	view := filepath.Join(viewsDir, "page.html")
	_ = os.WriteFile(view, []byte(`<p>v1 {{.}}</p>`), 0o644)

	app := latte.New(latte.Config{
		DisableBanner:   true,
		View:            filepath.Join(viewsDir, "*.html"),
		ReloadTemplates: true,
	})
	app.GET("/", func(ctx *latte.Ctx) error { _ = ctx.Render("page", "x"); return nil })

	if rec := do(app, http.MethodGet, "/", nil); rec.Body.String() != "<p>v1 x</p>" {
		t.Fatalf("initial render: %q", rec.Body.String())
	}

	// Edit the file and make sure its mtime changes, then wait past the
	// reload check interval (500ms).
	_ = os.WriteFile(view, []byte(`<p>v2 {{.}}</p>`), 0o644)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(view, future, future)
	time.Sleep(600 * time.Millisecond)

	if rec := do(app, http.MethodGet, "/", nil); rec.Body.String() != "<p>v2 x</p>" {
		t.Fatalf("reloaded render: %q", rec.Body.String())
	}
}

func TestTemplateLayoutsComponents(t *testing.T) {
	tmp := t.TempDir()
	for _, d := range []string{"layouts", "components", "pages"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("layouts/main.html", `{{define "main"}}<html><body>{{template "header" .}}<main>{{template "content" .}}</main></body></html>{{end}}`)
	write("components/header.html", `{{define "header"}}<header>{{.title}}</header>{{end}}`)
	write("pages/index.html", `{{define "content"}}<h1>Index</h1>{{end}}`)
	write("pages/transactions.html", `{{define "content"}}<h1>Transactions</h1>{{end}}`)

	app := latte.New(latte.Config{DisableBanner: true, View: filepath.Join(tmp, "**", "*.html")})
	app.GET("/tx", func(ctx *latte.Ctx) error {
		return ctx.Render("pages/transactions", latte.Map{"title": "Movimentações | Konta"})
	})
	app.GET("/index", func(ctx *latte.Ctx) error {
		return ctx.Render("pages/index", latte.Map{"title": "Home"})
	})
	app.GET("/base", func(ctx *latte.Ctx) error {
		// allow resolving by base name too
		return ctx.Render("transactions", latte.Map{"title": "Base"})
	})

	rec := do(app, http.MethodGet, "/tx", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<h1>Transactions</h1>") || !strings.Contains(rec.Body.String(), "<header>Movimentações | Konta</header>") {
		t.Fatalf("layout render failed: %d %q", rec.Code, rec.Body.String())
	}
	rec = do(app, http.MethodGet, "/index", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<h1>Index</h1>") || !strings.Contains(rec.Body.String(), "<header>Home</header>") {
		t.Fatalf("index render failed: %d %q", rec.Code, rec.Body.String())
	}
	rec = do(app, http.MethodGet, "/base", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<h1>Transactions</h1>") {
		t.Fatalf("base-name render failed: %d %q", rec.Code, rec.Body.String())
	}
}

func TestTemplateLayoutWithTrailingNewlineInPage(t *testing.T) {
	tmp := t.TempDir()
	for _, d := range []string{"layouts", "components", "pages"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Plain layout with no {{define "main"}} wrapper.
	write("layouts/main.html", `<html><body>{{template "header" .}}<main>{{template "content" .}}</main></body></html>`)
	write("components/header.html", `{{define "header"}}<header>{{.title}}</header>{{end}}`)
	// Trailing newline outside {{define}} must not make the page "non-empty".
	write("pages/index.html", "{{define \"content\"}}<h1>Index {{.title}}</h1>{{end}}\n")

	app := latte.New(latte.Config{DisableBanner: true, View: filepath.Join(tmp, "**", "*.html")})
	app.GET("/", func(ctx *latte.Ctx) error {
		return ctx.Render("pages/index", latte.Map{"title": "Home"})
	})

	rec := do(app, http.MethodGet, "/", nil)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "<h1>Index Home</h1>") || !strings.Contains(body, "<header>Home</header>") || !strings.Contains(body, "<html>") {
		t.Fatalf("layout render with trailing newline failed: %d %q", rec.Code, body)
	}
}

func TestTemplateDirectoryView(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "hello.html"), []byte("Hello {{.}}"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := latte.New(latte.Config{DisableBanner: true, View: tmp})
	app.GET("/", func(ctx *latte.Ctx) error { return ctx.Render("hello", "World") })
	rec := do(app, http.MethodGet, "/", nil)
	if rec.Code != 200 || rec.Body.String() != "Hello World" {
		t.Fatalf("dir view render failed: %d %q", rec.Code, rec.Body.String())
	}
}

// --- concurrency ---

func TestConcurrentRequests(t *testing.T) {
	app := newApp()
	app.Use(latte.RequestID(), latte.CORS())
	app.GET("/users/:id", func(ctx *latte.Ctx) error {
		_ = ctx.JSON(latte.Map{"id": ctx.Param("id")})
		return nil
	})

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				id := fmt.Sprintf("%d-%d", g, i)
				rec := do(app, http.MethodGet, "/users/"+id, nil)
				if !strings.Contains(rec.Body.String(), `"id":"`+id+`"`) {
					t.Errorf("context leaked between requests: want %s, got %s", id, rec.Body.String())
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// --- benchmarks ---

func BenchmarkStaticJSON(b *testing.B) {
	app := newApp()
	payload := latte.Map{"hello": "world"}
	app.GET("/json", func(ctx *latte.Ctx) error {
		_ = ctx.JSON(payload)
		return nil
	})

	req := httptest.NewRequest(http.MethodGet, "/json", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
	}
}

func BenchmarkParamRoute(b *testing.B) {
	app := newApp()
	app.GET("/users/:id/posts/:pid", func(ctx *latte.Ctx) error {
		_ = ctx.Text(ctx.Param("id"))
		return nil
	})

	req := httptest.NewRequest(http.MethodGet, "/users/123/posts/456", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
	}
}

func BenchmarkCtxParamNoAlloc(b *testing.B) {
	app := newApp()
	app.GET("/users/:id", func(ctx *latte.Ctx) error {
		id := ctx.Param("id")
		_, _ = json.Marshal(id)
		_ = ctx.SendStatus(200)
		return nil
	})
	req := httptest.NewRequest(http.MethodGet, "/users/42", nil)
	w := discardResponseWriter{header: make(http.Header)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		app.ServeHTTP(w, req)
	}
}

// BenchmarkRouterOnly measures routing + middleware chain with no response body.
func BenchmarkRouterOnly(b *testing.B) {
	app := newApp()
	app.Use(func(ctx *latte.Ctx) error { ctx.Next(); return nil })
	app.GET("/api/v1/users/:id/posts/:pid", func(ctx *latte.Ctx) error { return nil })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/users/1/posts/2", nil)
	w := discardResponseWriter{header: make(http.Header)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		app.ServeHTTP(w, req)
	}
}

// BenchmarkRender measures a template render through the full stack, in parallel.
func BenchmarkRender(b *testing.B) {
	viewsDir := b.TempDir()
	_ = os.WriteFile(filepath.Join(viewsDir, "index.html"), []byte(`<h1>{{.title}}</h1>`), 0o644)

	app := latte.New(latte.Config{DisableBanner: true, View: filepath.Join(viewsDir, "*.html")})
	app.GET("/", func(ctx *latte.Ctx) error {
		_ = ctx.Render("index", latte.Map{"title": "latte"})
		return nil
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		w := discardResponseWriter{header: make(http.Header)}
		for pb.Next() {
			clear(w.header)
			app.ServeHTTP(w, req)
		}
	})
}

type discardResponseWriter struct {
	header http.Header
}

func (d discardResponseWriter) Header() http.Header         { return d.header }
func (d discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d discardResponseWriter) WriteHeader(int)             {}
