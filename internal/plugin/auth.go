package plugin

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// CoreClaims are the claims of a token issued by nabu-core for a plugin.
type CoreClaims struct {
	Sub   string   `json:"sub"`
	Aud   string   `json:"aud"`
	Uid   string   `json:"uid"`
	Exp   int64    `json:"exp"`
	Scope []string `json:"scope"`
	Conv  string   `json:"conv"`
}

type jwksCache struct {
	mu    sync.Mutex
	url   string
	keys  map[string]ed25519.PublicKey
	until time.Time
}

func (c *jwksCache) key(ctx context.Context, jwksURL, kid string) (ed25519.PublicKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.url == jwksURL && time.Now().Before(c.until) && c.keys[kid] != nil {
		return c.keys[kid], nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			X   string `json:"x"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, err
	}
	keys := map[string]ed25519.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" {
			continue
		}
		b, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(b) != ed25519.PublicKeySize {
			continue
		}
		keys[k.Kid] = ed25519.PublicKey(b)
	}
	c.url, c.keys, c.until = jwksURL, keys, time.Now().Add(10*time.Minute)
	if keys[kid] == nil {
		return nil, errors.New("unknown signing key")
	}
	return keys[kid], nil
}

var jwks jwksCache

// verifyToken verifies an Ed25519 JWT from nabu-core with the core JWKS.
func verifyToken(ctx context.Context, cfg Config, tok string) (*CoreClaims, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	headRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	var head struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(headRaw, &head) != nil || head.Alg != "EdDSA" {
		return nil, errors.New("unsupported token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c CoreClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, err
	}
	if c.Aud != "nabu:plugin:dashboards" {
		return nil, errors.New("audience mismatch")
	}
	if c.Exp > 0 && time.Now().Unix() >= c.Exp {
		return nil, errors.New("token expired")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, err
	}
	pub, err := jwks.key(ctx, cfg.JWKS(), head.Kid)
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, errors.New("bad signature")
	}
	return &c, nil
}

func bearer(r *http.Request) string {
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

func authenticate(cfg Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, err := verifyToken(r.Context(), cfg, bearer(r))
			if err != nil {
				writeJSONStatus(w, http.StatusUnauthorized, map[string]any{
					"error": map[string]any{"code": "unauthorized", "message": err.Error()},
				})
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), claimsKey{}, claims)))
		})
	}
}

type claimsKey struct{}

func claimsFrom(ctx context.Context) *CoreClaims {
	c, _ := ctx.Value(claimsKey{}).(*CoreClaims)
	return c
}
