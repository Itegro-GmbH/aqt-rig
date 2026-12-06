package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
)

// randomToken is 32 random bytes in URL-safe base64.
func randomToken() string {
	b := make([]byte, 32)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// loadKey reads the key that signs the forms' CSRF tokens, and makes one on first start.
func loadKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, "session.key")
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) >= 32 {
		return raw, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read the key: %w", err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create the data folder: %w", err)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, fmt.Errorf("write the key: %w", err)
	}
	return key, nil
}

func (s *Server) sign(payload []byte) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// identityOf returns who sent the request, from the token Cloudflare Access adds to every
// request it lets through.
func (s *Server) identityOf(r *http.Request) (identity, error) {
	if s.cfg.NoLogin {
		return identity{Email: "local", Subject: "local"}, nil
	}
	token := r.Header.Get(accessHeader)
	if token == "" {
		return identity{}, errNoAccessToken
	}
	return s.access.verify(r.Context(), token)
}

// csrfToken is bound to the person and to their Cloudflare Access login, so a new login makes
// new tokens.
func (s *Server) csrfToken(id identity) string {
	return s.sign([]byte("csrf\x00" + id.Subject + "\x00" + id.Email + "\x00" + strconv.FormatInt(id.IssuedAt, 10)))
}

// checkCSRF accepts a form only with the token of the login that posts it, and only from the
// hub's own pages.
func (s *Server) checkCSRF(r *http.Request, id identity) bool {
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.cfg.PublicURL {
		return false
	}
	return hmac.Equal([]byte(r.PostFormValue("csrf")), []byte(s.csrfToken(id)))
}
