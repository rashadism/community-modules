// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// keyRefreshInterval bounds how often an unknown key ID sends the verifier back to the issuer.
	keyRefreshInterval = 30 * time.Second
	maxDiscoveryBytes  = 1 << 20
)

// Actor is the identity in a token Substrate's egress gateway attaches to an actor's call.
type Actor struct {
	Atespace string `json:"atespace"`
	Name     string `json:"actorName"`
	UID      string `json:"actorUID"`
}

type actorClaims struct {
	jwt.RegisteredClaims
	Actor Actor `json:"actor.ate.dev"`
}

type TokenVerifier struct {
	issuer string
	client *http.Client

	mu      sync.Mutex
	keys    map[string]crypto.PublicKey
	fetched time.Time
}

func NewTokenVerifier(issuer string, client *http.Client) *TokenVerifier {
	return &TokenVerifier{issuer: issuer, client: client}
}

// Verify returns the actor a token names if the issuer signed it for audience.
func (v *TokenVerifier) Verify(ctx context.Context, token, audience string) (*Actor, error) {
	var claims actorClaims
	_, err := jwt.ParseWithClaims(token, &claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return v.key(ctx, kid)
	},
		jwt.WithValidMethods([]string{"ES256", "RS256"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, err
	}
	if claims.Actor.Atespace == "" || claims.Actor.Name == "" ||
		claims.Subject != "actor/"+claims.Actor.Atespace+"/"+claims.Actor.Name {
		return nil, errors.New("token names no actor")
	}
	return &claims.Actor, nil
}

func (v *TokenVerifier) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if key, ok := v.keys[kid]; ok {
		return key, nil
	}
	if time.Since(v.fetched) < keyRefreshInterval {
		return nil, fmt.Errorf("unknown key %q", kid)
	}
	// A failed fetch counts too, or every call would retry a slow issuer.
	v.fetched = time.Now()
	keys, err := v.fetch(context.WithoutCancel(ctx))
	if err != nil {
		return nil, err
	}
	v.keys = keys
	if key, ok := keys[kid]; ok {
		return key, nil
	}
	return nil, fmt.Errorf("unknown key %q", kid)
}

func (v *TokenVerifier) fetch(ctx context.Context) (map[string]crypto.PublicKey, error) {
	var discovery struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := v.getJSON(ctx, v.issuer+"/.well-known/openid-configuration", &discovery); err != nil {
		return nil, err
	}
	if discovery.Issuer != v.issuer {
		return nil, fmt.Errorf("issuer document names %q, want %q", discovery.Issuer, v.issuer)
	}
	if !strings.HasPrefix(discovery.JWKSURI, v.issuer+"/") {
		return nil, fmt.Errorf("key set %q is not served by the issuer", discovery.JWKSURI)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := v.getJSON(ctx, discovery.JWKSURI, &set); err != nil {
		return nil, err
	}
	keys := make(map[string]crypto.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if key, err := k.public(); err == nil && k.Kid != "" {
			keys[k.Kid] = key
		}
	}
	return keys, nil
}

func (v *TokenVerifier) getJSON(ctx context.Context, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch %s: status %d", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxDiscoveryBytes)).Decode(out)
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func (k jwk) public() (crypto.PublicKey, error) {
	switch k.Kty {
	case "EC":
		if k.Crv != "P-256" {
			return nil, fmt.Errorf("unsupported curve %q", k.Crv)
		}
		x, err := b64Int(k.X)
		if err != nil {
			return nil, err
		}
		y, err := b64Int(k.Y)
		if err != nil {
			return nil, err
		}
		key := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
		if _, err := key.ECDH(); err != nil {
			return nil, fmt.Errorf("invalid EC key: %w", err)
		}
		return key, nil
	case "RSA":
		n, err := b64Int(k.N)
		if err != nil {
			return nil, err
		}
		e, err := b64Int(k.E)
		if err != nil || !e.IsInt64() || e.Int64() > 1<<31-1 {
			return nil, errors.New("invalid RSA exponent")
		}
		if n.BitLen() < 2048 {
			return nil, errors.New("RSA key is too short")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	}
	return nil, fmt.Errorf("unsupported key type %q", k.Kty)
}

func b64Int(s string) (*big.Int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) == 0 {
		return nil, errors.New("invalid key encoding")
	}
	return new(big.Int).SetBytes(raw), nil
}
