// Package auth guards the API so only administrators can read logs and metrics.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// RoleAdmin is the only role allowed through in jwt mode.
const RoleAdmin = "admin"

// CookieName is the HttpOnly JWT cookie the data backend sets at login (Path=/api).
const CookieName = "auth_token"

// Errors returned by a Verifier.
var (
	ErrInvalidToken = errors.New("invalid token")
	ErrExpired      = errors.New("token expired")
)

// Claims are the parts of a token log-api cares about.
type Claims struct {
	Subject string `json:"sub"`
	Role    string `json:"role"`
	Expiry  int64  `json:"exp"`
	NotBef  int64  `json:"nbf"`
}

// Verifier checks a token and returns its claims.
// The signing scheme (shared secret or JWKS) follows whatever the data
// backend uses when it starts issuing tokens; HS256 is the current implementation.
type Verifier interface {
	Verify(token string) (Claims, error)
}

// Middleware wraps the protected routes.
type Middleware func(http.Handler) http.Handler

// ErrorWriter writes {"error": msg} with status (provided by the api package).
type ErrorWriter func(w http.ResponseWriter, status int, msg string)

// None lets every request through. Local development and demos only.
func None() Middleware {
	return func(next http.Handler) http.Handler { return next }
}

// tokenFromRequest returns the JWT from "Authorization: Bearer <jwt>" or, without one, the auth cookie.
// An explicit Bearer token wins: a bad one is rejected instead of falling back to the cookie.
func tokenFromRequest(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(token)
	}
	if c, err := r.Cookie(CookieName); err == nil {
		return c.Value
	}
	return ""
}

// JWT requires a token (Bearer header or auth cookie) with role == admin.
func JWT(v Verifier, writeErr ErrorWriter) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := tokenFromRequest(r)
			if token == "" {
				writeErr(w, http.StatusUnauthorized, "로그인이 필요해요.")
				return
			}
			claims, err := v.Verify(token)
			if err != nil {
				writeErr(w, http.StatusUnauthorized, "로그인 정보가 올바르지 않거나 만료됐어요. 다시 로그인해 주세요.")
				return
			}
			if claims.Role != RoleAdmin {
				writeErr(w, http.StatusForbidden, "관리자만 볼 수 있어요.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// HS256 verifies JWTs signed with a shared secret.
type HS256 struct {
	Secret []byte
	Now    func() time.Time
	Leeway time.Duration
}

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

// Verify checks the signature, alg, exp and nbf.
func (h HS256) Verify(token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, ErrInvalidToken
	}
	var hdr header
	if err := decodeSegment(parts[0], &hdr); err != nil || hdr.Alg != "HS256" {
		return Claims{}, ErrInvalidToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	mac := hmac.New(sha256.New, h.Secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return Claims{}, ErrInvalidToken
	}
	var c Claims
	if err := decodeSegment(parts[1], &c); err != nil {
		return Claims{}, ErrInvalidToken
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	t := now().Unix()
	leeway := int64(h.Leeway / time.Second)
	if c.Expiry == 0 || t > c.Expiry+leeway {
		return Claims{}, ErrExpired
	}
	if c.NotBef != 0 && t+leeway < c.NotBef {
		return Claims{}, ErrInvalidToken
	}
	return c, nil
}

func decodeSegment(seg string, out any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// SignHS256 creates a token; used by tests and local tooling.
func SignHS256(secret []byte, c Claims) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	unsigned := enc(header{Alg: "HS256", Typ: "JWT"}) + "." + enc(c)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(unsigned))
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
