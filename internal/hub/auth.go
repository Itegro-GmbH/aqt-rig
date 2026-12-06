package hub

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	sessionCookie = "aqt_rig_hub_session"
	stateCookie   = "aqt_rig_hub_oauth_state"
	sessionLength = 12 * time.Hour
	stateLength   = 10 * time.Minute
)

var errNotAllowed = errors.New("this GitHub account may not use the hub")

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

// loadSessionKey reads the key that signs sessions, and makes one on first start.
func loadSessionKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, "session.key")
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) >= 32 {
		return raw, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read the session key: %w", err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create the data folder: %w", err)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, fmt.Errorf("write the session key: %w", err)
	}
	return key, nil
}

type session struct {
	Login   string `json:"login"`
	Expires int64  `json:"exp"`
}

func (s *Server) sign(payload []byte) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// cookie is HttpOnly and SameSite=Lax, and Secure unless the hub runs on http://localhost. A
// negative maxAge deletes it.
func (s *Server) cookie(name, value, path string, maxAge time.Duration) *http.Cookie {
	age := int(maxAge.Seconds())
	if maxAge < 0 {
		age = -1
	}
	//nolint:gosec // Secure is off only for a hub at http://localhost, the one http URL LoadConfig accepts.
	return &http.Cookie{Name: name, Value: value, Path: path, MaxAge: age, HttpOnly: true, Secure: s.cfg.secure(), SameSite: http.SameSiteLaxMode}
}

func (s *Server) setSession(w http.ResponseWriter, login string) {
	payload, _ := json.Marshal(session{Login: login, Expires: s.now().Add(sessionLength).Unix()})
	value := base64.RawURLEncoding.EncodeToString(payload) + "." + s.sign(payload)
	http.SetCookie(w, s.cookie(sessionCookie, value, "/", sessionLength))
}

// sessionOf returns the logged-in person and the raw cookie value, which the CSRF token is bound
// to.
func (s *Server) sessionOf(r *http.Request) (login, raw string, ok bool) {
	if s.cfg.NoLogin {
		return "local", "local", true
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", "", false
	}
	encoded, sig, found := strings.Cut(c.Value, ".")
	if !found {
		return "", "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || !hmac.Equal([]byte(sig), []byte(s.sign(payload))) {
		return "", "", false
	}
	var sess session
	if json.Unmarshal(payload, &sess) != nil || s.now().Unix() >= sess.Expires || sess.Login == "" {
		return "", "", false
	}
	return sess.Login, c.Value, true
}

func (s *Server) csrfToken(raw string) string {
	return s.sign([]byte("csrf\x00" + raw))
}

// checkCSRF accepts a form only with the token of the session that posts it, and only from the
// hub's own pages.
func (s *Server) checkCSRF(r *http.Request, raw string) bool {
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.cfg.PublicURL {
		return false
	}
	return hmac.Equal([]byte(r.PostFormValue("csrf")), []byte(s.csrfToken(raw)))
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.NoLogin {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	state := randomToken()
	http.SetCookie(w, s.cookie(stateCookie, state, "/auth/", stateLength))
	q := url.Values{
		"client_id":    {s.cfg.GitHub.ClientID},
		"redirect_uri": {s.cfg.PublicURL + "/auth/callback"},
		"state":        {state},
		"allow_signup": {"false"},
	}
	if s.cfg.GitHub.Org != "" {
		q.Set("scope", "read:org")
	}
	http.Redirect(w, r, s.cfg.GitHub.AuthorizeURL+"?"+q.Encode(), http.StatusSeeOther)
}

func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(stateCookie)
	if err != nil || c.Value == "" || !hmac.Equal([]byte(c.Value), []byte(r.URL.Query().Get("state"))) {
		s.page(w, r, http.StatusBadRequest, "message", messagePage{Title: "Login expired", Text: "The login took too long or started elsewhere. Log in again."})
		return
	}
	http.SetCookie(w, s.cookie(stateCookie, "", "/auth/", -1))
	login, err := s.githubLogin(r.Context(), r.URL.Query().Get("code"))
	if errors.Is(err, errNotAllowed) {
		s.log.Warn("login refused", "login", login)
		s.page(w, r, http.StatusForbidden, "message", messagePage{Title: "Not allowed", Text: "The GitHub account " + login + " may not use this hub."})
		return
	}
	if err != nil {
		s.log.Error("login failed", "error", err)
		s.page(w, r, http.StatusBadGateway, "message", messagePage{Title: "Login failed", Text: "GitHub did not confirm the login. Try again."})
		return
	}
	s.log.Info("login", "login", login)
	s.setSession(w, login)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if _, raw, ok := s.sessionOf(r); ok && s.checkCSRF(r, raw) {
		http.SetCookie(w, s.cookie(sessionCookie, "", "/", -1))
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// githubLogin trades the code for a token, and returns the account's login when it may use the
// hub. The token is used for these two questions and then dropped.
func (s *Server) githubLogin(ctx context.Context, code string) (string, error) {
	if code == "" {
		return "", errors.New("GitHub sent no code")
	}
	form := url.Values{
		"client_id":     {s.cfg.GitHub.ClientID},
		"client_secret": {s.cfg.GitHub.ClientSecret},
		"code":          {code},
		"redirect_uri":  {s.cfg.PublicURL + "/auth/callback"},
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := s.githubJSON(ctx, http.MethodPost, s.cfg.GitHub.TokenURL, "", strings.NewReader(form.Encode()), &tok); err != nil {
		return "", fmt.Errorf("exchange the code: %w", err)
	}
	if tok.AccessToken == "" {
		return "", fmt.Errorf("exchange the code: %s", tok.Error)
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := s.githubJSON(ctx, http.MethodGet, s.cfg.GitHub.APIURL+"/user", tok.AccessToken, nil, &user); err != nil {
		return "", fmt.Errorf("read the account: %w", err)
	}
	if user.Login == "" {
		return "", errors.New("read the account: GitHub sent no login")
	}
	if slices.Contains(s.cfg.GitHub.Users, strings.ToLower(user.Login)) {
		return user.Login, nil
	}
	if s.cfg.GitHub.Org != "" {
		var m struct {
			State string `json:"state"`
		}
		err := s.githubJSON(ctx, http.MethodGet, s.cfg.GitHub.APIURL+"/user/memberships/orgs/"+url.PathEscape(s.cfg.GitHub.Org), tok.AccessToken, nil, &m)
		if err == nil && m.State == "active" {
			return user.Login, nil
		}
		// GitHub answers 404 for an account outside the org, and 403 where the org restricts OAuth apps.
		var status statusError
		notMember := errors.As(err, &status) && (status == http.StatusNotFound || status == http.StatusForbidden)
		if err != nil && !notMember {
			return "", fmt.Errorf("read the membership in %s: %w", s.cfg.GitHub.Org, err)
		}
	}
	return user.Login, errNotAllowed
}

type statusError int

func (e statusError) Error() string { return "GitHub answered " + strconv.Itoa(int(e)) }

func (s *Server) githubJSON(ctx context.Context, method, target, token string, body io.Reader, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return statusError(resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into)
}
