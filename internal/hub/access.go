package hub

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// accessHeader carries the token Cloudflare Access signs for every request it lets through.
const accessHeader = "Cf-Access-Jwt-Assertion"

const (
	// clockSkew is how far the hub's clock and Cloudflare's may differ.
	clockSkew = time.Minute
	// keysFresh is how long the hub uses Cloudflare's keys before it fetches them again.
	keysFresh = time.Hour
	// keysRetry is how long the hub waits before it fetches the keys again for a token signed
	// with a key it does not know, so that made-up tokens cannot make it ask Cloudflare on every
	// request.
	keysRetry = 30 * time.Second
)

var (
	errNoAccessToken = errors.New("the request did not come through Cloudflare Access")
	errBadToken      = errors.New("the Cloudflare Access token is not valid")
)

// identity is who Cloudflare Access let through.
type identity struct {
	Email    string
	Subject  string
	IssuedAt int64
}

// accessVerifier checks the tokens of one Cloudflare Access application against its team's
// keys.
type accessVerifier struct {
	team   string // https://<team>.cloudflareaccess.com
	aud    string
	client *http.Client
	now    func() time.Time

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type accessClaims struct {
	Iss   string    `json:"iss"`
	Aud   audiences `json:"aud"`
	Exp   int64     `json:"exp"`
	Nbf   int64     `json:"nbf"`
	Iat   int64     `json:"iat"`
	Email string    `json:"email"`
	Sub   string    `json:"sub"`
}

// audiences is a JWT aud, which may be one string or a list.
type audiences []string

func (a *audiences) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = []string{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// verify checks a token's signature and claims and returns the person it names.
func (v *accessVerifier) verify(ctx context.Context, token string) (identity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return identity{}, errBadToken
	}
	var head jwtHeader
	if err := decodeSegment(parts[0], &head); err != nil || head.Alg != "RS256" || head.Kid == "" {
		return identity{}, errBadToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return identity{}, errBadToken
	}
	key, err := v.key(ctx, head.Kid)
	if err != nil {
		return identity{}, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
		return identity{}, errBadToken
	}
	var c accessClaims
	if err := decodeSegment(parts[1], &c); err != nil {
		return identity{}, errBadToken
	}
	if err := c.check(v.team, v.aud, v.now()); err != nil {
		return identity{}, err
	}
	return identity{Email: c.Email, Subject: c.Sub, IssuedAt: c.Iat}, nil
}

func (c accessClaims) check(team, aud string, now time.Time) error {
	switch {
	case c.Iss != team:
		return fmt.Errorf("%w: it is from %q, not %q", errBadToken, c.Iss, team)
	case !slices.Contains(c.Aud, aud):
		return fmt.Errorf("%w: it is for another Access application", errBadToken)
	case c.Exp == 0 || now.After(time.Unix(c.Exp, 0).Add(clockSkew)):
		return fmt.Errorf("%w: it expired", errBadToken)
	case c.Nbf != 0 && now.Add(clockSkew).Before(time.Unix(c.Nbf, 0)):
		return fmt.Errorf("%w: it is not valid yet", errBadToken)
	case c.Email == "":
		// A service token has a common_name and no email; the hub's pages are for people.
		return fmt.Errorf("%w: it names no person", errBadToken)
	}
	return nil
}

func decodeSegment(seg string, into any) error {
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// key returns the team's key with this id, and fetches the keys again when they are old or
// when the id is new, since Cloudflare rotates them.
func (v *accessVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	key, known := v.keys[kid]
	age := now.Sub(v.fetchedAt)
	if known && age < keysFresh {
		return key, nil
	}
	if !known && v.keys != nil && age < keysRetry {
		return nil, errBadToken
	}
	keys, err := v.fetch(ctx)
	if err != nil {
		if known {
			// Cloudflare is not reachable: the key the hub has still signs this token.
			return key, nil
		}
		return nil, err
	}
	v.keys, v.fetchedAt = keys, now
	if key, ok := keys[kid]; ok {
		return key, nil
	}
	return nil, errBadToken
}

type jwks struct {
	Keys []struct {
		Kid string `json:"kid"`
		Kty string `json:"kty"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

func (v *accessVerifier) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.team+"/cdn-cgi/access/certs", nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch the Cloudflare Access keys: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch the Cloudflare Access keys: %s answered %d", v.team, resp.StatusCode)
	}
	var set jwks
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, fmt.Errorf("read the Cloudflare Access keys: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		exp := int(new(big.Int).SetBytes(e).Int64())
		if exp < 3 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
	}
	if len(keys) == 0 {
		return nil, errors.New("read the Cloudflare Access keys: there are none")
	}
	return keys, nil
}
