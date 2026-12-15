// Command example shows the main features of the latte framework.
//
//	go run ./example/
package main

import (
	"log"
	"net/http"

	latte "github.com/claudiovictors/latte-go"
)

// authMiddleware rejects requests without an Authorization header.
// A real app would validate a JWT or session here.
func authMiddleware(ctx *latte.Ctx) error {
	if ctx.Header("Authorization") == "" {
		ctx.AbortWithJSON(http.StatusUnauthorized, latte.Map{
			"error": "missing Authorization header",
		})
		return nil
	}
	ctx.Set("user_id", "usr_123")
	return ctx.Next()
}

func main() {
	app := latte.New(latte.Config{
		View:         "example/views/*.html",
		Static:       "example/public/",
		StaticPrefix: "/public",
		EnvFiles:     []string{"example/.env", "example/config.toml"},

		// Development only: re-parse templates when the files change.
		// Set to false in production.
		ReloadTemplates: true,
	})

	app.Use(
		latte.Recover(),
		latte.Logger(),
		latte.RequestID(),
		latte.CORS(),
	)

	// Read configuration once at startup instead of on every request.
	appName := app.Env("APP_NAME", "latte Framework")
	appVersion := app.Env("app.version", "1.0.0")

	// Render a template.
	app.GET("/", func(ctx *latte.Ctx) error {
		return ctx.Render("index", latte.Map{
			"title":   appName,
			"version": appVersion,
		})
	})

	// Route params, typed parsing and a clean error response.
	app.GET("/users/:id", func(ctx *latte.Ctx) error {
		id, err := ctx.ParamIntOk("id")
		if err != nil {
			return ctx.Status(http.StatusNotFound).Map(latte.Map{
				"message": "user not found",
			})
		}
		return ctx.JSON(http.StatusOK, latte.Map{
			"id":    id,
			"query": ctx.Query("filter", "none"),
		})
	})

	// Multipart form with a file upload.
	app.POST("/users", func(ctx *latte.Ctx) error {
		name := ctx.Form("name")
		age := ctx.FormInt("age")
		file := ctx.FormFile("avatar")
		if file == nil {
			return ctx.Status(http.StatusBadRequest).Map(latte.Map{
				"message": "avatar file is required",
			})
		}

		savedPath, err := ctx.Move("uploads", file)
		if err != nil {
			return ctx.Status(http.StatusInternalServerError).Map(latte.Map{
				"error": err.Error(),
			})
		}

		return ctx.JSON(http.StatusCreated, latte.Map{
			"name": name,
			"age":  age,
			"file": savedPath,
		})
	})

	// Route-scoped middleware with With.
	app.With(authMiddleware).GET("/dashboard", func(ctx *latte.Ctx) error {
		return ctx.JSON(latte.Map{
			"status":  "ok",
			"user_id": ctx.GetString("user_id"),
		})
	})

	// Route group with a shared prefix and middleware.
	api := app.Group("/api/v1", authMiddleware)
	api.GET("/me", func(ctx *latte.Ctx) error {
		return ctx.JSON(latte.Map{"user_id": ctx.GetString("user_id")})
	})

	// Webhook protected by an HMAC-SHA256 signature.
	app.With(latte.WebhookHMAC(app.Env("WEBHOOK_SECRET", "dev-secret"))).
		WEBHOOK("/webhooks/payments", func(ctx *latte.Ctx) error {
			return ctx.JSON(latte.Map{"received": ctx.BodyString()})
		})

	port := app.Env("APP_PORT", ":8080")
	log.Fatal(app.Run(port))
}
