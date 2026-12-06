// Package hub is the server machines report their aqt-rig status to: a list of every machine
// with its health, an install command that enrolls a new one, and the endpoint that takes the
// reports.
package hub

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Aquitano/aqt-rig/internal/config"
)

// MaxReport is the largest report body the hub takes.
const MaxReport = 1 << 20

// InstallValid is how long an install command works when no report arrives.
const InstallValid = 24 * time.Hour

var profileName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// Server holds the hub's state and serves it.
type Server struct {
	cfg     Config
	store   *Store
	key     []byte
	log     *slog.Logger
	now     func() time.Time
	access  *accessVerifier
	version string
	// profiles reads the config repo's profiles for the Add machine form.
	profiles *profileReader
}

// Options are what tests and main pass beyond the config.
type Options struct {
	Log     *slog.Logger
	Now     func() time.Time
	Client  *http.Client
	Version string
}

// NewServer opens the store in the config's data folder.
func NewServer(cfg Config, opts Options) (*Server, error) {
	store, err := OpenStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	key, err := loadKey(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, store: store, key: key, log: opts.Log, now: opts.Now, version: opts.Version}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.now == nil {
		s.now = time.Now
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if s.version == "" {
		s.version = "dev"
	}
	s.access = &accessVerifier{team: cfg.Access.Team, aud: cfg.Access.AUD, client: client, now: s.now}
	if s.profiles, err = newProfileReader(cfg.ConfigRepo, cfg.DataDir, s.log, s.now); err != nil {
		return nil, err
	}
	return s, nil
}

// Handler routes every request.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /api/report", s.handleReport)
	mux.HandleFunc("GET /install/{code}", s.handleInstall)
	mux.HandleFunc("GET /{$}", s.people(s.handleIndex))
	mux.HandleFunc("GET /machines/new", s.people(s.handleNewForm))
	mux.HandleFunc("POST /machines", s.people(s.handleAdd))
	mux.HandleFunc("GET /machines/{id}", s.people(s.handleMachine))
	mux.HandleFunc("POST /machines/{id}/install", s.people(s.handleNewInstall))
	mux.HandleFunc("POST /machines/{id}/delete", s.people(s.handleDelete))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin, not no-referrer: with no-referrer a browser sends "Origin: null" on a form
		// post, and checkCSRF would refuse every form.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type viewer struct {
	Login string
	CSRF  string
	// Logout is the Cloudflare Access logout URL, empty without a login.
	Logout string
}

// people lets a request through only with a valid Cloudflare Access token, and only with its CSRF
// token when it changes something.
func (s *Server) people(next func(http.ResponseWriter, *http.Request, viewer)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := s.identityOf(r)
		if err != nil {
			s.refuse(w, r, err)
			return
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
			if !s.checkCSRF(r, id) {
				http.Error(w, "the form is out of date: reload the page and try again", http.StatusForbidden)
				return
			}
		}
		v := viewer{Login: id.Email, CSRF: s.csrfToken(id)}
		if !s.cfg.NoLogin {
			v.Logout = "/cdn-cgi/access/logout"
		}
		next(w, r, v)
	}
}

// refuse answers a request without a valid Cloudflare Access token.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errNoAccessToken):
		s.log.Warn("request without a Cloudflare Access token", "path", r.URL.Path)
		s.page(w, r, http.StatusUnauthorized, "message", messagePage{
			Title: "Log in through Cloudflare",
			Text:  "The hub's pages open only through Cloudflare Access. Open " + s.cfg.PublicURL + " to log in.",
		})
	case errors.Is(err, errBadToken):
		s.log.Warn("request with a Cloudflare Access token the hub refuses", "path", r.URL.Path, "error", err)
		s.page(w, r, http.StatusForbidden, "message", messagePage{
			Title: "Login not accepted",
			Text:  "Cloudflare's login for this page is not valid for the hub. Open " + s.cfg.PublicURL + " again to log in anew.",
		})
	default:
		s.log.Error("check a Cloudflare Access token", "error", err)
		s.page(w, r, http.StatusServiceUnavailable, "message", messagePage{
			Title: "Login cannot be checked",
			Text:  "The hub could not fetch Cloudflare's keys to check the login. Try again in a minute.",
		})
	}
}

func bearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if token == "" {
		http.Error(w, "send the machine's report token", http.StatusUnauthorized)
		return
	}
	m, ok := s.store.MachineByToken(hashToken(token))
	if !ok {
		s.log.Warn("report with an unknown token")
		http.Error(w, "unknown report token", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxReport))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "the report is too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "read the report: "+err.Error(), http.StatusBadRequest)
		return
	}
	rep, err := ParseReport(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a := assessFor(m.ID, rep)
	at := s.now().UTC()
	event, source := limit(r.Header.Get("X-Aqt-Rig-Event"), 32), limit(r.Header.Get("X-Aqt-Rig-Source"), 32)
	received := Received{At: at, Event: event, Source: source, UserAgent: limit(r.UserAgent(), 128), Body: body}
	entry := Entry{At: at, Event: event, Source: source, Health: a.Health, Summary: limit(a.Summary(), 300)}
	if err := s.store.Record(m.ID, received, entry); err != nil {
		s.log.Error("save a report", "machine", m.ID, "error", err)
		http.Error(w, "the hub could not save the report", http.StatusInternalServerError)
		return
	}
	s.log.Info("report", "machine", m.ID, "event", event, "source", source, "health", a.Health)
	w.WriteHeader(http.StatusNoContent)
}

func limit(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (s *Server) handleInstall(w http.ResponseWriter, r *http.Request) {
	token := randomToken()
	m, err := s.store.TakeInstall(hashToken(r.PathValue("code")), hashToken(token), s.now().UTC())
	if errors.Is(err, ErrUnknownCode) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "echo 'aqt-rig hub: this install command expired or was replaced; make a new one in the hub' >&2; exit 1\n")
		return
	}
	if err != nil {
		s.log.Error("hand out an install script", "error", err)
		http.Error(w, "the hub could not save the new token", http.StatusInternalServerError)
		return
	}
	script, err := renderInstall(installValues{
		ID: m.ID, Hub: s.cfg.PublicURL, Repo: s.cfg.ConfigRepo, Profile: m.Profile,
		Version: s.cfg.AqtRigVersion, Releases: s.cfg.Releases, Token: token,
	})
	if err != nil {
		http.Error(w, "render the install script: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("install script fetched", "machine", m.ID)
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	_, _ = w.Write(script)
}

// newInstall makes an install code for a machine and returns the command that uses it.
func (s *Server) newInstall(id string) (string, error) {
	code := randomToken()
	err := s.store.SetInstall(id, Install{CodeHash: hashToken(code), ExpiresAt: s.now().UTC().Add(InstallValid)})
	if err != nil {
		return "", err
	}
	return "curl -fsSL " + s.cfg.PublicURL + "/install/" + code + " | sh", nil
}

func checkNewMachine(id, profile string, profiles profileList) string {
	if err := config.CheckID(id); err != nil {
		return "The id must be 1 to 64 letters, digits, dots, dashes or underscores, such as devbox-vincent."
	}
	if profile != "" && !profileName.MatchString(profile) {
		return "The profile must be 1 to 64 letters, digits, dots, dashes or underscores, or empty."
	}
	if profile != "" && len(profiles.Choices) > 0 && !profiles.has(profile) {
		return "The config repo has no profile " + profile + ". Pick one from the list."
	}
	return ""
}
