<div align="center">

<img src="assets/logo.png" alt="latte logo" width="140" height="140" />

# latte

**A fast, minimalist, zero-bloat web framework for Go**

*Radix Tree Router · Pooled `*Ctx` · Built-in Middlewares · HTML Templates · `.env` & `.toml` Config*

[![Go Reference](https://img.shields.io/badge/pkg.go.dev-reference-00ADD8?style=for-the-badge&logo=go&logoColor=white)](https://pkg.go.dev/github.com/claudiovictors/latte-go)
[![Go Version](https://img.shields.io/badge/Go-1.22+-00ADD8?style=for-the-badge&logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-0EA5E9?style=for-the-badge)](LICENSE)
[![Core Dependencies](https://img.shields.io/badge/Core_Deps-Zero-10B981?style=for-the-badge)](#why-latte)
[![AI Ready](https://img.shields.io/badge/AI_Ready-llms.txt-6366F1?style=for-the-badge)](llms.txt)

[Quick Start](#quick-start) · [Routing](#routing) · [Middleware](#middleware) · [Context API](#context-api) · [Templates & Static](#templates--static-files) · [Config](#configuration-env--toml) · [Server & Security](#server--security) · [Benchmarks](#benchmarks) · [AI Guide](llms.txt)

</div>

---

## Why latte?

*Latte* is Italian for milk: simple, smooth, and it goes with everything. **latte** is designed around two core principles: **raw speed** and **developer ergonomics**.

- **Fast Radix Tree Router**: Per-method compressed prefix trees with zero heap allocations on route matching and automatic static > parameter > wildcard precedence. Duplicate routes and conflicting parameter names are caught at startup.
- **Lock-Free Hot Path**: Middleware chains are prebuilt and cached per route, and read through atomics. Serving a request never takes a mutex in the framework core.
- **Pooled Context (`*latte.Ctx`)**: Request contexts and response buffers are recycled via `sync.Pool`, storing up to 16 route parameters inline without heap allocations.
- **Zero External Core Dependencies**: Routing, context, middlewares, templates, static serving, and `.env` parsing rely strictly on Go's standard library. Only [`github.com/BurntSushi/toml`](https://github.com/BurntSushi/toml) is used for `.toml` configuration files.
- **Clean, Composable Middleware**: Apply middlewares globally (`app.Use`), per-group (`app.Group`), per-scope (`app.With`), or fluently on a route (`route.Use`) — no messy trailing positional arguments.
- **Batteries Included**: Built-in `Logger`, `Recover`, `CORS`, `RequestID`, `SecureHeaders`, `BasicAuth`, `WebhookHMAC`, `RateLimit`, session & JWT auth, file uploads (`ctx.Move`), struct binding (`ctx.Bind`), body size limits, and graceful shutdown.
- **AI-Friendly**: Ships with [`llms.txt`](llms.txt) so Cursor, Claude Code, GitHub Copilot, and Windsurf understand latte's exact idioms immediately.

---

## Installation

Requires **Go 1.22 or newer**.

```bash
go get github.com/claudiovictors/latte-go@latest
```

Then import it in your code. The package name is `latte`, so the alias is optional, but it keeps the import clear for readers and tools:

```go
import latte "github.com/claudiovictors/latte-go"
```

To pin a specific release, use its tag:

```bash
go get github.com/claudiovictors/latte-go@v1.0.8
```

### Working on latte locally

If you are hacking on latte itself and want your app to use your local copy, add a `replace` directive to your app's `go.mod`:

```go
replace github.com/claudiovictors/latte-go => ../latte-go
```

Remove it before deploying, so your app builds from the published version.

---

## Quick Start

```go
package main

import (
	"log"

	latte "github.com/claudiovictors/latte-go"
)

func main() {
	app := latte.New(latte.Config{
		View:   "views/*.html",
		Static: "public/",
		Env:    "config.toml",
	})

	app.Use(latte.Recover(), latte.Logger())

	// Read configuration once at startup, not on every request.
	title := app.Env("APP_NAME", "Hello, latte!")

	app.GET("/", func(ctx *latte.Ctx) error {
		return ctx.Render("index", latte.Map{
			"title": title,
		})
	})

	app.GET("/users/:id", func(ctx *latte.Ctx) error {
		id, err := ctx.ParamIntOk("id")
		if err != nil {
			return ctx.Status(http.StatusNotFound).Map(latte.Map{
				"message": "user not found",
			})
		}
		return ctx.JSON(http.StatusOK, latte.Map{
			"id": id,
		})
	})

	log.Fatal(app.Run()) // default :3000 (also: app.Run(":8080") or app.Run("8080"))
}
```

---

## Routing

latte supports all standard HTTP methods plus `WEBHOOK` and `ANY`:

```go
app.GET("/users", listUsers)
app.POST("/users", createUser)
app.PUT("/users/:id", replaceUser)
app.PATCH("/users/:id", updateUser)
app.DELETE("/users/:id", deleteUser)
app.OPTIONS("/users", optionsUsers)
app.HEAD("/health", healthHead)

// Dedicated webhook helper (registers POST)
app.WEBHOOK("/hooks/stripe", handleStripeWebhook)

// Match all standard HTTP methods
app.ANY("/ping", func(ctx *latte.Ctx) error {
	return ctx.Text(ctx.Method())
})

// Match specific methods
app.Match([]string{"GET", "POST"}, "/form", handleForm)
```

### Path Patterns

| Pattern | Example Path | Extracted Params |
| :--- | :--- | :--- |
| Static | `/users/me` | — (highest priority) |
| Parameter | `/users/:id/posts/:pid` | `id`, `pid` |
| Wildcard | `/files/*filepath` | `filepath` |

Trailing slashes are normalized (`/users/7/` matches `/users/:id`) unless `Config.StrictRouting` is `true`.

### Route Conflicts

latte panics at startup instead of failing silently at runtime:

```go
app.GET("/users/:id", showUser)
app.GET("/users/:id", showUser)       // panic: duplicate route
app.GET("/users/:name/posts", posts)  // panic: :name conflicts with :id at the same position
```

Register all routes and middleware before calling `Listen`.

### Route Groups

```go
api := app.Group("/api/v1", authMiddleware)
api.GET("/profile", getProfile)
api.POST("/tokens", issueToken)

admin := api.Group("/admin", adminOnlyMiddleware)
admin.DELETE("/users/:id", banUser)
```

---

## Middleware

Every middleware uses the exact same `func(ctx *latte.Ctx) error` signature as route handlers. Call `ctx.Next()` to continue, or call `ctx.Abort*()` to stop the chain. Return an error to stop the chain and let the app error handler respond (when nothing was written yet).

```go
func authMiddleware(ctx *latte.Ctx) error {
	if ctx.Header("Authorization") == "" {
		ctx.AbortWithJSON(401, latte.Map{"error": "unauthorized"})
		return nil
	}
	ctx.Set("user_id", "usr_42")
	return ctx.Next()
}
```

> A middleware that returns without calling `ctx.Next()` still lets the chain continue, unless it wrote a response, called `Abort()`, or returned a non-nil error. Use `ctx.Abort()` (or `AbortWithJSON` / `AbortWithStatus`) to stop it without writing an error.

### Four Clean Ways to Apply Middleware

```go
// 1. Global (runs on all routes, including 404s)
app.Use(latte.Recover(), latte.Logger(), latte.CORS())

// 2. Scoped builder with .With(...)
app.With(authMiddleware).GET("/dashboard", dashboardHandler)

// 3. Fluent post-registration on *Route
app.GET("/settings", settingsHandler).Use(authMiddleware)

// 4. Group-level
v1 := app.Group("/v1", authMiddleware)
```

### Built-in Middlewares

| Middleware | Description |
| :--- | :--- |
| `latte.Logger(cfg...)` | Logs method, path, status, latency and client IP. Writes asynchronously through a buffer, so requests never wait on terminal or disk I/O |
| `latte.Recover()` | Recovers panics, logs the stack trace and returns `500` JSON cleanly |
| `latte.CORS(cfg...)` | Configurable CORS headers + automatic `OPTIONS` preflight |
| `latte.RequestID()` | Generates/propagates `X-Request-ID` header and `request_id` local |
| `latte.SecureHeaders()` | Adds `nosniff`, `X-Frame-Options`, `X-XSS-Protection`, `Referrer-Policy` |
| `latte.BasicAuth(fn)` | HTTP Basic Authentication; use `latte.ConstantTimeEquals` in your validator |
| `latte.WebhookHMAC(secret)` | Validates `sha256=<hex>` HMAC signatures (`X-Hub-Signature-256`) |
| `latte.RateLimit(n, win)` | Per-IP fixed-window rate limiter returning `429 Too Many Requests` |
| `latte.UseSession(cfg)` | Signed cookie session (load + auto-save on change). Put it before any handler that uses `ctx.Session()` |
| `latte.SessionAuth()` | Requires a logged-in session (`user_id` by default), else `401` |
| `latte.JWT(cfg)` | Verifies an HS256 `Authorization: Bearer <token>` (or cookie) and stores claims in `ctx` |

### Logger Options

```go
app.Use(latte.Logger(latte.LoggerConfig{
	Output: logFile, // any io.Writer, defaults to os.Stdout
	Skip: func(ctx *latte.Ctx) bool {
		return ctx.Path() == "/health" // don't log health checks
	},
}))
```

### Session auth (cookie)

`UseSession` loads a signed, HttpOnly cookie session and saves it only when changed. `SessionAuth` blocks requests that are not logged in.

```go
app := latte.New()
app.Use(latte.UseSession(latte.SessionConfig{Secret: app.Env("APP_KEY")}))

app.POST("/login", func(ctx *latte.Ctx) error {
	ctx.Session().Set("user_id", "usr_42") // marks the session dirty (saved on response)
	return ctx.JSON(latte.Map{"ok": true})
})

app.POST("/logout", func(ctx *latte.Ctx) error {
	ctx.Session().Destroy()
	return ctx.SendStatus(204)
})

app.With(latte.SessionAuth()).GET("/me", func(ctx *latte.Ctx) error {
	return ctx.JSON(latte.Map{"user_id": ctx.Session().GetString("user_id")})
})
```

`ctx.Session()` gives a per-request bag (`Get`/`GetString`/`Set`/`Delete`/`Destroy`/`Has`). Values must be JSON-serializable and persist only when `UseSession` is registered.

### JWT auth (HS256)

```go
secret := app.Env("JWT_SECRET")

// Issue a token
app.POST("/login", func(ctx *latte.Ctx) error {
	token, err := latte.SignJWT(secret, latte.Map{"sub": "usr_42"}, 24*time.Hour)
	if err != nil {
		return err
	}
	return ctx.JSON(latte.Map{"token": token})
})

// Protect routes (Authorization: Bearer <token>)
app.With(latte.JWT(latte.JWTConfig{Secret: secret})).GET("/me", func(ctx *latte.Ctx) error {
	claims := ctx.Get("jwt").(latte.Map) // full claims; "sub" is also stored as "user_id"
	return ctx.JSON(latte.Map{"user_id": ctx.GetString("user_id"), "claims": claims})
})
```

`JWTConfig` also accepts `Issuer` (validates `iss`), `CookieName` (read token from a cookie), and `ContextKey` (defaults to `"jwt"`). Use `latte.ParseJWT(secret, token)` to verify a token manually.

---

## Context API

### Responses (Chainable)

```go
ctx.JSON(data)                                       // 200 OK JSON
ctx.JSON(201, data)                                  // 201 Created JSON
ctx.Status(404).Map(latte.Map{"message": "missing"}) // Chainable status + Map
ctx.Send("hello")                                    // Smart sender (string, []byte, int, JSON)
ctx.Send(201, "created")                             // Status + smart payload
ctx.Text("plain text")                               // text/plain
ctx.String("hello %s", name)                         // formatted text/plain
ctx.HTML("<h1>Hello</h1>")                           // text/html
ctx.Render("index", latte.Map{"title": "Home"})      // Render HTML template
ctx.Redirect("/login", 302)                          // Redirect
ctx.SendFile("report.pdf")                           // Serve file
ctx.Download("report.pdf", "relatório.pdf")          // Attachment download (UTF-8 names supported)
ctx.SendStatus(204)                                  // Empty status response
```

### Params, Queries, Forms & File Uploads

```go
// URL Params
id := ctx.Param("id")
num := ctx.ParamInt("id")
numStrict, err := ctx.ParamIntOk("id")
price := ctx.ParamFloat("price")
active := ctx.ParamBool("active")

// Query String (?page=2&sort=asc)
page := ctx.QueryInt("page", 1)
sort := ctx.Query("sort", "asc")

// Forms & Multipart File Upload
name := ctx.Form("name")
age := ctx.FormInt("age")
file := ctx.FormFile("avatar")
if file == nil {
	return ctx.Status(400).Map(latte.Map{"error": "avatar is required"})
}
savedPath, err := ctx.Move("uploads", file) // Sanitizes filename & creates dir safely

// Raw Body & Auto-Binding (JSON or Form)
raw := ctx.Body()
text := ctx.BodyString()
body, readErr := ctx.BodyE() // also returns read errors, e.g. body too large

var input CreateUserInput
if err := ctx.Bind(&input); err != nil {
	return ctx.Status(400).Map(latte.Map{"error": err.Error()})
}
```

> **Note on Pooling:** `*latte.Ctx` instances are recycled after each request. Never store `*latte.Ctx` or use it from another goroutine after the handler returns — copy any needed strings/structs first.

---

## Templates & Static Files

```go
app := latte.New(latte.Config{
	View:            "views/*.html", // Also supports "views/**/*.html" or a directory like "views"
	ReloadTemplates: true,           // Development only: re-parse when files change
	Static:          "public/",      // Directory for static assets
	StaticPrefix:    "/public",      // Optional URL prefix (defaults to "/")
	ViewFuncs: template.FuncMap{
		"greet": func(s string) string { return "Hi, " + s },
	},
})
```

Templates are compiled once at startup and rendered into pooled buffers before the response is written, so a template error never sends half a page.

With `ReloadTemplates: true`, latte checks the template files for changes at most twice per second and only re-parses when a file was added, removed or modified. If an edit has a syntax error, the error is returned and the last good templates stay loaded. Leave it `false` in production.

### Layouts & components

`View` can point to a nested template tree. Folders named `layouts`/`layout` are treated as layouts, and `components`/`partials`/`shared`/`includes` as shared templates. Files under other folders (e.g. `pages/`) are pages.

```
views/
├── components/
│   ├── header.html
│   └── sidebar.html
├── layouts/
│   └── main.html
└── pages/
    ├── index.html
    └── transactions.html
```

```html
<!-- layouts/main.html -->
{{define "main"}}
<html><body>
  {{template "header" .}}
  <main>{{template "content" .}}</main>
</body></html>
{{end}}

<!-- components/header.html -->
{{define "header"}}<header>{{.title}}</header>{{end}}

<!-- pages/transactions.html -->
{{define "content"}}<h1>Movimentações</h1>{{end}}
```

```go
// Renders pages/transactions.html inside the layout.
ctx.Render("pages/transactions", latte.M{"title": "Movimentações | Konta"})
// Also works by base name when unambiguous:
ctx.Render("transactions", latte.M{"title": "Movimentações | Konta"})
```

Each page is compiled against the shared layout/component set, so different pages can define the same block name (like `content`) without collisions.

**Built-in template helpers:** `upper`, `lower`, `trim`, `safeHTML`, `json`, `now`, `year`, `formatDate`, `contains`, `hasPrefix`, `hasSuffix`, `join`, `sprintf`.

Static files are only checked when no dynamic route matches, and directories are served only when they contain an `index.html` (no directory listings).

---

## Configuration (`.env` & `.toml`)

latte loads `.env` files natively (supporting comments, `export`, single/double quotes, and `${VAR}` expansion) and `.toml` files via `BurntSushi/toml`:

```go
app := latte.New(latte.Config{
	EnvFiles: []string{".env", "config.toml"},
})

port := app.Env("APP_PORT", ":8080")
workers := app.EnvInt("WORKERS", 4)
debug := app.EnvBool("DEBUG", false)

// Nested TOML keys like [server] port = 8080 are also flattened:
tomlPort := app.EnvInt("server.port") // or app.EnvInt("SERVER_PORT")

// Or decode TOML directly into a typed struct:
var cfg MyAppConfig
_ = app.BindConfig(&cfg)
```

Lookup precedence: **OS Environment** → **Loaded `.env` / `.toml`** → **Optional Default**. Values from `.env` are exported to the process environment, but existing OS variables are never overwritten.

---

## Server & Security

```go
app := latte.New(latte.Config{
	MaxBodyBytes:      5 << 20,          // request body limit (default 10 MB)
	ReadHeaderTimeout: 5 * time.Second,  // default 10s, protects against slow-header clients
	ReadTimeout:       15 * time.Second,
	WriteTimeout:      15 * time.Second,
	IdleTimeout:       60 * time.Second,
	TrustProxyHeaders: true,             // only behind a reverse proxy you control
})
```

- **Body limits**: bodies larger than `MaxBodyBytes` make `ctx.BodyE()`, `ctx.BindJSON()` and `ctx.Bind()` return an `*http.MaxBytesError` instead of silently truncating the payload. `WebhookHMAC` answers `413` in that case.
- **Client IP**: by default `ctx.IP()` uses the TCP peer address. With `TrustProxyHeaders: true` it reads `X-Forwarded-For` and `X-Real-IP` first. Enable it only behind Nginx, Caddy or a load balancer; otherwise clients can fake their IP and bypass `RateLimit`.
- **Debug mode**: `Config.Debug` (or `APP_DEBUG` / `app_debug` / `app.debug` in env/config) shows internal error details in responses. Keep it `false` in production.
- **Graceful shutdown**: `app.Run()` (default `:3000`) listens and waits for `SIGINT`/`SIGTERM`, giving in-flight requests up to 10 seconds to finish. You can pass an address and/or timeout: `app.Run(":8080")`, `app.Run("8080")`, `app.Run(":8080", 30*time.Second)`. For a plain server without signal handling use `app.Listen(":8080")` / `app.ListenTLS(":8443", "cert.pem", "key.pem")`.

---

## Benchmarks

Measured with `go test -v -bench=. -benchmem ./...` on `linux/amd64` (`Intel Core m5-6Y54 @ 1.10GHz`, Go 1.26.8):

| Benchmark | Time / op | Bytes / op | Allocs / op |
| :--- | :--- | :--- | :--- |
| `BenchmarkCtxParamNoAlloc-4` | **439.1 ns/op** | 24 B/op | 2 allocs/op |
| `BenchmarkParamRoute-4` | **1915 ns/op** | 1008 B/op | 9 allocs/op |
| `BenchmarkStaticJSON-4` | **2648 ns/op** | 1136 B/op | 13 allocs/op |

*(In `BenchmarkStaticJSON` and `BenchmarkParamRoute`, allocations are dominated by `httptest.NewRecorder()` and `encoding/json`.)*

---

## AI Coding Assistants

latte includes [`llms.txt`](llms.txt) at the repository root with complete API signatures, patterns, and guardrails tailored for **Cursor**, **Claude Code**, **Antigravity**, **Windsurf**, and **GitHub Copilot**.

Point your AI assistant to `@llms.txt` when building apps with latte.

---

## Roadmap

1. **Zero-Alloc Hot-Path Encoder**: Optional fast JSON serializer for `latte.Map` and pooled `gzip` compression middleware.
2. **Automatic `405 Method Not Allowed`**: Cross-tree check when a path exists under another HTTP method, setting the `Allow` header.
3. **Declarative Validation**: Built-in `validate:"required,min=3,email"` tag support inside `ctx.Bind(&dto)` with zero external dependencies.
4. **Template Layouts**: First-class `Layout` support (`{{template "content" .}}`) for shared HTML shells.
5. **Server-Sent Events (`ctx.SSE`)**: Built-in streaming helper using `http.Flusher`.
6. **Optional `fasthttp` Adapter**: Build-tagged engine option for extreme microbenchmark workloads while keeping `net/http` as default.

---

## Contributing

Issues and pull requests are welcome at [github.com/claudiovictors/latte-go](https://github.com/claudiovictors/latte-go). Before opening a PR, run:

```bash
go vet ./...
go test -race ./...
```

---

## License

Released under the [MIT License](LICENSE).