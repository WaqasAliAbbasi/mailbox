package main

// Every request to /mcp carries one of warden's access tokens: an EdDSA JWT for this app, checked here offline against
// warden's published key. Nothing about it is stored.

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

	"github.com/modelcontextprotocol/go-sdk/auth"
)

const (
	jwksMaxAge     = time.Hour   // refetch keys this often, so a rotated key is picked up
	jwksMinRefetch = time.Minute // an unknown kid triggers a refetch at most this often: forged kids can't hammer warden
)

type wardenVerifier struct {
	issuer, resource string
	jwksURL          string
	client           *http.Client
	now              func() time.Time

	mu      sync.Mutex
	keys    map[string]ed25519.PublicKey
	fetched time.Time // the last fetch that worked
	tried   time.Time // the last fetch, whether it worked or not
}

func newWardenVerifier(issuer, resource string) *wardenVerifier {
	return &wardenVerifier{
		issuer:   issuer,
		resource: resource,
		jwksURL:  issuer + "/jwks.json",
		client: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now: time.Now,
	}
}

var b64 = base64.RawURLEncoding

// verify is the SDK's TokenVerifier. A bad token is auth.ErrInvalidToken (a 401 that sends Claude to warden); warden
// being unreachable is any other error (a 500: re-authorizing wouldn't help).
func (v *wardenVerifier) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, auth.ErrInvalidToken
	}
	var header struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}
	// Only EdDSA, only access tokens: no algorithm is taken from the token itself.
	if !decodeSegment(parts[0], &header) || header.Alg != "EdDSA" || header.Typ != "at+jwt" {
		return nil, auth.ErrInvalidToken
	}
	key, err := v.key(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := b64.DecodeString(parts[2])
	if key == nil || err != nil || !ed25519.Verify(key, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, auth.ErrInvalidToken
	}
	var claims struct {
		Iss   string `json:"iss"`
		Aud   string `json:"aud"`
		Sub   string `json:"sub"`
		Scope string `json:"scope"`
		Exp   int64  `json:"exp"`
	}
	if !decodeSegment(parts[1], &claims) || claims.Iss != v.issuer || claims.Aud != v.resource || claims.Sub == "" {
		return nil, auth.ErrInvalidToken
	}
	exp := time.Unix(claims.Exp, 0)
	if !exp.After(v.now()) {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{Scopes: strings.Fields(claims.Scope), Expiration: exp, UserID: claims.Sub}, nil
}

func decodeSegment(segment string, into any) bool {
	raw, err := b64.DecodeString(segment)
	return err == nil && json.Unmarshal(raw, into) == nil
}

// key returns warden's key for kid, or nil if warden has none by that name. warden is asked at most once a
// jwksMinRefetch, whether the last try worked or not: while it is down, requests don't each wait on it in turn.
func (v *wardenVerifier) key(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	k, known := v.keys[kid]
	if known && now.Sub(v.fetched) < jwksMaxAge {
		return k, nil
	}
	if now.Sub(v.tried) < jwksMinRefetch {
		if v.keys == nil {
			return nil, errors.New("warden's keys are unavailable; try again shortly")
		}
		return k, nil // a stale key is still trusted, an unknown kid is still unknown
	}
	v.tried = now
	keys, err := v.fetch(ctx)
	if err != nil {
		if known { // warden briefly unreachable: keep trusting the key we already have
			return k, nil
		}
		return nil, err
	}
	v.keys, v.fetched = keys, now
	return keys[kid], nil
}

func (v *wardenVerifier) fetch(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching warden's keys: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching warden's keys: HTTP %d", res.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kty, Crv, X, Kid, Alg string
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&set); err != nil {
		return nil, fmt.Errorf("reading warden's keys: %w", err)
	}
	keys := map[string]ed25519.PublicKey{}
	for _, k := range set.Keys {
		x, err := b64.DecodeString(k.X)
		if k.Kty == "OKP" && k.Crv == "Ed25519" && (k.Alg == "" || k.Alg == "EdDSA") && err == nil && len(x) == ed25519.PublicKeySize {
			keys[k.Kid] = ed25519.PublicKey(x)
		}
	}
	return keys, nil
}
