package latte

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// jwtHeader is the fixed HS256 header, encoded once.
var jwtHeader = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

// JWTConfig configures the JWT auth middleware.
type JWTConfig struct {
	// Secret verifies HS256 signatures. Required.
	Secret string

	// Issuer, when set, requires the "iss" claim to match.
	Issuer string

	// ContextKey is the locals key that receives the claims map (default "jwt").
	// When the token has a string "sub" claim, it is also stored as "user_id".
	ContextKey string

	// CookieName, when set, is read if the Authorization header has no bearer token.
	CookieName string
}

// JWT rejects requests that do not carry a valid HS256 bearer token.
//
//	app.With(latte.JWT(latte.JWTConfig{Secret: app.Env("JWT_SECRET")})).GET("/me", me)
func JWT(cfg JWTConfig) HandlerFunc {
	if strings.TrimSpace(cfg.Secret) == "" {
		panic("latte: JWT secret is required")
	}
	if cfg.ContextKey == "" {
		cfg.ContextKey = "jwt"
	}

	return func(ctx *Ctx) error {
		raw := bearerToken(ctx.Header("Authorization"))
		if raw == "" && cfg.CookieName != "" {
			raw = ctx.Cookie(cfg.CookieName)
		}
		if raw == "" {
			return rejectJWT(ctx, "missing token")
		}
		claims, err := ParseJWT(cfg.Secret, raw)
		if err != nil {
			return rejectJWT(ctx, err.Error())
		}
		if cfg.Issuer != "" && claimString(claims, "iss") != cfg.Issuer {
			return rejectJWT(ctx, "invalid issuer")
		}
		ctx.Set(cfg.ContextKey, claims)
		if sub := claimString(claims, "sub"); sub != "" {
			ctx.Set("user_id", sub)
		}
		return ctx.Next()
	}
}

func rejectJWT(ctx *Ctx, reason string) error {
	ctx.Abort()
	if ctx.app.Debug() {
		return ctx.Status(401).JSON(Map{"error": "unauthorized", "reason": reason})
	}
	return ctx.Status(401).JSON(Map{"error": "unauthorized"})
}

// SignJWT builds an HS256 token. claims are copied; "iat" and "exp" are set
// when missing. ttl defaults to 24h when "exp" is not already present.
func SignJWT(secret string, claims Map, ttl time.Duration) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("latte: jwt secret is required")
	}
	payload := make(Map, len(claims)+2)
	for k, v := range claims {
		payload[k] = v
	}
	now := time.Now().Unix()
	if _, ok := payload["iat"]; !ok {
		payload["iat"] = now
	}
	if _, ok := payload["exp"]; !ok {
		if ttl <= 0 {
			ttl = 24 * time.Hour
		}
		payload["exp"] = now + int64(ttl.Seconds())
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	unsigned := jwtHeader + "." + base64.RawURLEncoding.EncodeToString(body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(unsigned))
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// ParseJWT verifies an HS256 token and returns its claims.
// Expired tokens and tokens whose alg is not HS256 are rejected.
func ParseJWT(secret, token string) (Map, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("latte: malformed jwt")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("latte: malformed jwt header")
	}
	var header struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return nil, errors.New("latte: malformed jwt header")
	}
	if !strings.EqualFold(header.Alg, "HS256") {
		return nil, errors.New("latte: unexpected jwt alg")
	}

	unsigned := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("latte: malformed jwt signature")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(unsigned))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, errors.New("latte: invalid jwt signature")
	}

	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("latte: malformed jwt payload")
	}
	var claims Map
	if err := json.Unmarshal(body, &claims); err != nil {
		return nil, errors.New("latte: malformed jwt payload")
	}
	if exp, ok := claimUnix(claims["exp"]); ok && time.Now().Unix() >= exp {
		return nil, errors.New("latte: jwt expired")
	}
	return claims, nil
}

func bearerToken(header string) string {
	const prefix = "Bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

func claimString(claims Map, key string) string {
	v, _ := claims[key].(string)
	return v
}

func claimUnix(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
