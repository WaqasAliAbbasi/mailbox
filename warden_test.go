package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

const testResource = "https://mailbox.example/mcp"

// fakeWarden serves a JWKS with one key and signs tokens with it.
type fakeWarden struct {
	*httptest.Server
	fetches atomic.Int32
	down    atomic.Bool

	mu   sync.Mutex // the served key can rotate while the server runs
	priv ed25519.PrivateKey
	kid  string
}

func (w *fakeWarden) rotate(kid string) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	w.mu.Lock()
	w.priv, w.kid = priv, kid
	w.mu.Unlock()
}

func (w *fakeWarden) current() (ed25519.PrivateKey, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.priv, w.kid
}

func newFakeWarden(t *testing.T) *fakeWarden {
	t.Helper()
	w := &fakeWarden{}
	w.rotate("k1")
	w.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.fetches.Add(1)
		if w.down.Load() || r.URL.Path != "/jwks.json" {
			http.Error(rw, "no", http.StatusServiceUnavailable)
			return
		}
		priv, kid := w.current()
		_ = json.NewEncoder(rw).Encode(map[string]any{"keys": []map[string]string{
			{"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "kid": kid, "x": b64.EncodeToString(priv.Public().(ed25519.PublicKey))},
		}})
	}))
	t.Cleanup(w.Close)
	return w
}

type claims map[string]any

func (w *fakeWarden) validClaims(now time.Time) claims {
	return claims{"iss": w.URL, "aud": testResource, "sub": "owner", "scope": "mailbox:read mailbox:write", "exp": now.Add(time.Hour).Unix()}
}

func (w *fakeWarden) sign(header map[string]string, c claims) string {
	h, _ := json.Marshal(header)
	p, _ := json.Marshal(c)
	signed := b64.EncodeToString(h) + "." + b64.EncodeToString(p)
	priv, _ := w.current()
	return signed + "." + b64.EncodeToString(ed25519.Sign(priv, []byte(signed)))
}

func (w *fakeWarden) token(c claims) string {
	_, kid := w.current()
	return w.sign(map[string]string{"alg": "EdDSA", "typ": "at+jwt", "kid": kid}, c)
}

func verifierAt(w *fakeWarden, now *time.Time) *wardenVerifier {
	v := newWardenVerifier(w.URL, testResource)
	v.now = func() time.Time { return *now }
	return v
}

func TestVerifyAcceptsAValidToken(t *testing.T) {
	w := newFakeWarden(t)
	now := time.Now()
	info, err := verifierAt(w, &now).verify(context.Background(), w.token(w.validClaims(now)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.UserID != "owner" || len(info.Scopes) != 2 || info.Scopes[1] != "mailbox:write" {
		t.Fatalf("got %+v", info)
	}
}

func TestVerifyRefuses(t *testing.T) {
	w := newFakeWarden(t)
	now := time.Now()
	with := func(key string, value any) string {
		c := w.validClaims(now)
		if value == nil {
			delete(c, key)
		} else {
			c[key] = value
		}
		return w.token(c)
	}
	valid := w.token(w.validClaims(now))
	forger := &fakeWarden{}
	forger.rotate("k1")
	forged := forger.sign(map[string]string{"alg": "EdDSA", "typ": "at+jwt", "kid": "k1"}, w.validClaims(now))

	cases := map[string]string{
		"not a JWT":             "abc",
		"alg none":              w.sign(map[string]string{"alg": "none", "typ": "at+jwt", "kid": "k1"}, w.validClaims(now)),
		"alg HS256":             w.sign(map[string]string{"alg": "HS256", "typ": "at+jwt", "kid": "k1"}, w.validClaims(now)),
		"not an access token":   w.sign(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": "k1"}, w.validClaims(now)),
		"unknown kid":           w.sign(map[string]string{"alg": "EdDSA", "typ": "at+jwt", "kid": "nope"}, w.validClaims(now)),
		"signed by another key": forged,
		"tampered payload":      strings.Split(valid, ".")[0] + "." + b64.EncodeToString([]byte(`{"iss":"x"}`)) + "." + strings.Split(valid, ".")[2],
		"bad signature":         valid[:len(valid)-4] + "AAAA",
		"wrong issuer":          with("iss", "https://evil.example"),
		"another app's token":   with("aud", "https://life.example/mcp"),
		"audience as a list":    with("aud", []string{testResource}),
		"no subject":            with("sub", nil),
		"expired":               with("exp", now.Add(-time.Second).Unix()),
		"expiring right now":    with("exp", now.Unix()),
		"no expiry":             with("exp", nil),
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := verifierAt(w, &now).verify(context.Background(), token, nil)
			if !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("want ErrInvalidToken, got %v", err)
			}
		})
	}
}

func TestUnknownKidsDontHammerWarden(t *testing.T) {
	w := newFakeWarden(t)
	now := time.Now()
	v := verifierAt(w, &now)
	bogus := w.sign(map[string]string{"alg": "EdDSA", "typ": "at+jwt", "kid": "bogus"}, w.validClaims(now))
	for range 10 {
		_, _ = v.verify(context.Background(), bogus, nil)
	}
	if n := w.fetches.Load(); n != 1 {
		t.Fatalf("10 unknown kids within a minute fetched the keys %d times, want 1", n)
	}
	now = now.Add(jwksMinRefetch)
	_, _ = v.verify(context.Background(), bogus, nil)
	if n := w.fetches.Load(); n != 2 {
		t.Fatalf("after a minute: %d fetches, want 2", n)
	}
}

func TestRotatedKeyIsPickedUp(t *testing.T) {
	w := newFakeWarden(t)
	now := time.Now()
	v := verifierAt(w, &now)
	if _, err := v.verify(context.Background(), w.token(w.validClaims(now)), nil); err != nil {
		t.Fatal(err)
	}
	w.rotate("k2")
	now = now.Add(jwksMinRefetch)
	if _, err := v.verify(context.Background(), w.token(w.validClaims(now)), nil); err != nil {
		t.Fatalf("token from the rotated key: %v", err)
	}
}

func TestWardenDown(t *testing.T) {
	w := newFakeWarden(t)
	now := time.Now()
	v := verifierAt(w, &now)
	token := w.token(w.validClaims(now))
	if _, err := v.verify(context.Background(), token, nil); err != nil {
		t.Fatal(err)
	}
	w.down.Store(true)
	now = now.Add(jwksMaxAge + time.Minute)
	token = w.token(w.validClaims(now))
	if _, err := v.verify(context.Background(), token, nil); err != nil {
		t.Fatalf("a known key should still be trusted while warden is down: %v", err)
	}

	// Never having reached warden is a server error, not a bad token: re-authorizing wouldn't help.
	cold := verifierAt(w, &now)
	_, err := cold.verify(context.Background(), token, nil)
	if err == nil || errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("want a non-token error, got %v", err)
	}
}

// While warden is down, it is asked at most once a minute: not on every request, each waiting on it in turn.
func TestWardenDownIsntAskedOnEveryRequest(t *testing.T) {
	w := newFakeWarden(t)
	now := time.Now()
	v := verifierAt(w, &now)
	if _, err := v.verify(context.Background(), w.token(w.validClaims(now)), nil); err != nil {
		t.Fatal(err)
	}
	w.down.Store(true)
	now = now.Add(jwksMaxAge)
	token := w.token(w.validClaims(now))
	for range 10 {
		if _, err := v.verify(context.Background(), token, nil); err != nil {
			t.Fatalf("a known key: %v", err)
		}
	}
	if n := w.fetches.Load(); n != 2 {
		t.Fatalf("10 requests with warden down fetched %d times in all, want 2", n)
	}

	cold := verifierAt(w, &now)
	for range 10 {
		if _, err := cold.verify(context.Background(), token, nil); err == nil || errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("want a non-token error, got %v", err)
		}
	}
	if n := w.fetches.Load(); n != 3 {
		t.Fatalf("never having had the keys: %d fetches in all, want 3", n)
	}
	w.down.Store(false)
	now = now.Add(jwksMinRefetch)
	if _, err := cold.verify(context.Background(), token, nil); err != nil {
		t.Fatalf("warden back: %v", err)
	}
}

func TestJWKSIgnoresOtherKeyTypes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte(`{"keys":[
			{"kty":"RSA","kid":"rsa","n":"AQAB","e":"AQAB"},
			{"kty":"OKP","crv":"X25519","kid":"x","x":"` + b64.EncodeToString(make([]byte, 32)) + `"},
			{"kty":"OKP","crv":"Ed25519","alg":"RS256","kid":"alg","x":"` + b64.EncodeToString(make([]byte, 32)) + `"},
			{"kty":"OKP","crv":"Ed25519","kid":"short","x":"AAAA"}]}`))
	}))
	defer srv.Close()
	keys, err := newWardenVerifier(srv.URL, testResource).fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("want no usable keys, got %v", keys)
	}
}

func TestJWKSDoesntFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.RedirectHandler("https://evil.example/jwks.json", http.StatusFound))
	defer srv.Close()
	if _, err := newWardenVerifier(srv.URL, testResource).fetch(context.Background()); err == nil {
		t.Fatal("a redirect should not be followed")
	}
}
