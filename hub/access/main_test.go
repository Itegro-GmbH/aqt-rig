package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// fakeAccess is a Cloudflare Access team: it serves its keys and signs tokens with them.
type fakeAccess struct {
	team  string
	key   *rsa.PrivateKey
	kid   string
	certs *int
}

const testAUD = "4714c1358e65fe4b408ad6d432a5f878f08194bdb4752441fd56faefa9b2b6f2"

func startAccess(t *testing.T) *fakeAccess {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a := &fakeAccess{key: key, kid: "k1", certs: new(int)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cdn-cgi/access/certs" {
			http.NotFound(w, r)
			return
		}
		*a.certs++
		e := big.NewInt(int64(a.key.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": a.kid, "kty": "RSA", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(a.key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(e),
		}}})
	}))
	t.Cleanup(srv.Close)
	a.team = srv.URL
	return a
}

// token signs claims the way Access does, with the team's issuer and the hub's audience unless
// the claims name others.
func (a *fakeAccess) token(t *testing.T, now time.Time, claims map[string]any) string {
	t.Helper()
	c := map[string]any{
		"iss": a.team, "aud": []string{testAUD}, "email": "vincent@example.com", "sub": "user-1",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(24 * time.Hour).Unix(), "type": "app",
	}
	maps.Copy(c, claims)
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": a.kid, "typ": "JWT"})
	body, _ := json.Marshal(c)
	signed := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestGateway(t *testing.T) {
	a := startAccess(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(accessHeader) != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Rig-Hub-Proxy") != "" || r.Host == "public.example" {
			t.Error("unexpected forwarding of operator headers")
		}
		if (r.Header.Get("Authorization") != "") != (r.URL.Path == "/api/report" || r.URL.Path == "/api/router/observe") {
			t.Error("only reports and router measurements carry authorization")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := gateway(&accessVerifier{team: a.team, aud: testAUD, now: time.Now, client: backend.Client()}, target)
	for _, tc := range []struct {
		method, path, token string
		want                int
	}{
		{"GET", "/healthz", "", 204},
		{"POST", "/api/report", "", 204},
		{"GET", "/api/report", "", 403},
		{"POST", "/api/router/observe", "", 204},
		{"GET", "/api/router/observe", "", 403},
		{"POST", "/api/router/observe/", "", 403},
		{"GET", "/api/fleet", "", 403},
		{"GET", "/api/fleet", a.token(t, time.Now(), map[string]any{"aud": "other"}), 403},
		{"GET", "/api/fleet", a.token(t, time.Now(), nil), 204},
		{"POST", "/api/clients", "", 403},
	} {
		r := httptest.NewRequest(tc.method, "https://public.example"+tc.path, nil)
		r.Header.Set(accessHeader, tc.token)
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("Cookie", "test=value")
		r.Header.Set("X-Rig-Hub-Proxy", "test")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s %s got %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
}
