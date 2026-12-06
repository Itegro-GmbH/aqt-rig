package hub

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aquitano/aqt-rig/internal/config"
	"github.com/Aquitano/aqt-rig/internal/report"
	"github.com/Aquitano/aqt-rig/internal/state"
	"github.com/Aquitano/aqt-rig/internal/status"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

type hubUnderTest struct {
	srv   *Server
	url   string
	clock *clock
}

func startHub(t *testing.T, change func(*Config)) hubUnderTest {
	t.Helper()
	cfg := Config{
		Addr: "127.0.0.1:0", DataDir: t.TempDir(), PublicURL: "http://127.0.0.1",
		ConfigRepo: "https://github.com/acme/rig.git", AqtRigVersion: DefaultAqtRigVersion,
		Releases: defaultReleases, NoLogin: true,
	}
	if change != nil {
		change(&cfg)
	}
	c := &clock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	srv, err := NewServer(cfg, Options{Now: c.now, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	srv.cfg.PublicURL = ts.URL
	return hubUnderTest{srv: srv, url: ts.URL, clock: c}
}

func noRedirects() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func do(t *testing.T, client *http.Client, method, target string, form url.Values) (int, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(context.Background(), method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

var (
	commandLine = regexp.MustCompile(`curl -fsSL (\S+/install/[A-Za-z0-9_-]+) \| sh`)
	tokenLine   = regexp.MustCompile(`(?m)^token='([A-Za-z0-9_-]+)'$`)
)

// addMachine adds a machine through the form and returns the install URL the page shows.
func (h hubUnderTest) addMachine(t *testing.T, id, profile string) string {
	t.Helper()
	code, page := do(t, noRedirects(), http.MethodPost, h.url+"/machines", url.Values{"id": {id}, "profile": {profile}, "csrf": {h.srv.csrfToken(identity{Email: "local", Subject: "local"})}})
	if code != http.StatusOK {
		t.Fatalf("add %s: %d\n%s", id, code, page)
	}
	m := commandLine.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("the page shows no install command:\n%s", page)
	}
	return m[1]
}

// fetchToken fetches the install script and returns the token in it.
func fetchToken(t *testing.T, installURL string) (string, string) {
	t.Helper()
	code, script := do(t, http.DefaultClient, http.MethodGet, installURL, nil)
	if code != http.StatusOK {
		t.Fatalf("install script: %d\n%s", code, script)
	}
	m := tokenLine.FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("the script holds no token:\n%s", script)
	}
	return m[1], script
}

func statusBody(t *testing.T, id string, change func(*status.Status)) []byte {
	t.Helper()
	at := time.Date(2026, 12, 6, 11, 59, 0, 0, time.UTC)
	s := status.Status{
		SchemaVersion: status.SchemaVersion,
		Machine:       status.Machine{Name: "devbox", ID: id, Profile: "lin-vincent", OS: config.OS("linux"), AqtRigVersion: "0.3.1"},
		Repo:          status.Repo{Path: "/home/vincent/.dotfiles", Branch: "main", Head: strings.Repeat("a", 40)},
		Sync:          status.Sync{State: state.SyncOK, LastOKAt: &at, IntervalSeconds: 3600},
		Apply:         status.Apply{State: status.ApplyOK},
		Upgrade:       status.Upgrade{State: status.UpgradeOK},
		Timer:         status.Timer{State: status.TimerOn},
	}
	if change != nil {
		change(&s)
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func send(t *testing.T, h hubUnderTest, token string, body []byte) error {
	t.Helper()
	return report.Send(context.Background(), http.DefaultClient, report.Report{
		URL: h.url + "/api/report", Token: token, Event: report.Sync, Source: report.Scheduled, Version: "0.3.1", Body: body,
	})
}

func TestEnrollAndReport(t *testing.T) {
	h := startHub(t, nil)
	installURL := h.addMachine(t, "devbox-vincent", "lin-vincent")
	token, script := fetchToken(t, installURL)
	for _, want := range []string{"id='devbox-vincent'", "profile='lin-vincent'", "repo='https://github.com/acme/rig.git'", "version='0.3.1'", `--report-url "$hub/api/report"`} {
		if !strings.Contains(script, want) {
			t.Errorf("the script lacks %s", want)
		}
	}
	if err := send(t, h, token, statusBody(t, "devbox-vincent", nil)); err != nil {
		t.Fatalf("aqt-rig's report: %v", err)
	}
	m, _ := h.srv.store.Machine("devbox-vincent")
	if m.Last == nil || m.Last.Event != "sync" || m.Last.Source != "scheduled" || m.Install != nil {
		t.Fatalf("the hub saved %+v", m)
	}
	_, page := do(t, http.DefaultClient, http.MethodGet, h.url+"/", nil)
	for _, want := range []string{"devbox-vincent", "badge h-ok", "lin-vincent", "0.3.1", "1 minute ago"} {
		if !strings.Contains(page, want) {
			t.Errorf("the list lacks %q", want)
		}
	}
	code, _ := do(t, http.DefaultClient, http.MethodGet, installURL, nil)
	if code != http.StatusNotFound {
		t.Errorf("the install command still works after the first report: %d", code)
	}
}

func TestReportsTheHubRefuses(t *testing.T) {
	h := startHub(t, nil)
	token, _ := fetchToken(t, h.addMachine(t, "laptop", ""))
	body := statusBody(t, "laptop", nil)
	cases := []struct {
		name, token string
		body        []byte
		want        string
	}{
		{"no token", "", body, "401"},
		{"unknown token", "nope", body, "401"},
		{"not JSON", token, []byte("<html>"), "400"},
		{"no schema", token, []byte(`{"machine":{}}`), "400"},
		{"too large", token, []byte(`{"x":"` + strings.Repeat("a", MaxReport) + `"}`), "413"},
	}
	for _, c := range cases {
		err := send(t, h, c.token, c.body)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %s", c.name, err, c.want)
		}
	}
	if m, _ := h.srv.store.Machine("laptop"); m.Last != nil {
		t.Errorf("a refused report was saved")
	}
}

func TestTokenOnAnotherMachineFails(t *testing.T) {
	h := startHub(t, nil)
	token, _ := fetchToken(t, h.addMachine(t, "laptop", ""))
	if err := send(t, h, token, statusBody(t, "other", nil)); err != nil {
		t.Fatal(err)
	}
	m, _ := h.srv.store.Machine("laptop")
	a := Assess(m, h.clock.t)
	if a.Health != Failing || !strings.Contains(a.Issues[0], "names the machine other") {
		t.Errorf("got %+v", a)
	}
}

func TestErrorBodyFails(t *testing.T) {
	h := startHub(t, nil)
	token, _ := fetchToken(t, h.addMachine(t, "laptop", ""))
	body := []byte(`{"schema_version": 1, "machine": {"id": "laptop", "aqt_rig_version": "0.3.1"}, "error": "state.json is broken"}` + "\n")
	if err := send(t, h, token, body); err != nil {
		t.Fatal(err)
	}
	m, _ := h.srv.store.Machine("laptop")
	if a := Assess(m, h.clock.t); a.Health != Failing || !strings.Contains(a.Summary(), "state.json is broken") {
		t.Errorf("got %+v", a)
	}
}

func TestEachFetchReplacesTheToken(t *testing.T) {
	h := startHub(t, nil)
	installURL := h.addMachine(t, "laptop", "")
	first, _ := fetchToken(t, installURL)
	second, _ := fetchToken(t, installURL)
	if first == second {
		t.Fatal("two fetches gave the same token")
	}
	if err := send(t, h, first, statusBody(t, "laptop", nil)); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("the replaced token still reports: %v", err)
	}
	if err := send(t, h, second, statusBody(t, "laptop", nil)); err != nil {
		t.Errorf("the new token: %v", err)
	}
}

func TestInstallCommandExpires(t *testing.T) {
	h := startHub(t, nil)
	installURL := h.addMachine(t, "laptop", "")
	h.clock.t = h.clock.t.Add(InstallValid)
	code, body := do(t, http.DefaultClient, http.MethodGet, installURL, nil)
	if code != http.StatusNotFound || !strings.Contains(body, "exit 1") {
		t.Errorf("an expired command: %d %s", code, body)
	}
}

func TestInstallScriptIsValidShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	script, err := renderInstall(installValues{ID: "a", Hub: "https://hub.example", Repo: "https://x/it's.git", Profile: "p", Version: "0.3.1", Releases: defaultReleases, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/install.sh"
	if err := os.WriteFile(path, script, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(context.Background(), sh, "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	out, err := exec.CommandContext(context.Background(), sh, "-c", "printf %s "+shellQuote(`it's "$HOME" $(x)`)).Output()
	if err != nil || string(out) != `it's "$HOME" $(x)` {
		t.Errorf("shellQuote: %q %v", out, err)
	}
}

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

func startHubBehindAccess(t *testing.T) (hubUnderTest, *fakeAccess) {
	t.Helper()
	a := startAccess(t)
	h := startHub(t, func(c *Config) {
		c.NoLogin = false
		c.Access = Access{Team: a.team, AUD: testAUD}
	})
	return h, a
}

// as is a client that sends a Cloudflare Access token with every request.
func as(token string) *http.Client { return asFrom(token, "") }

// asFrom also sends an Origin header, as a browser does with a form.
func asFrom(token, origin string) *http.Client {
	return &http.Client{
		Transport:     headerTransport{token, origin},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type headerTransport struct{ token, origin string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(accessHeader, h.token)
	if h.origin != "" {
		r.Header.Set("Origin", h.origin)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestPagesNeedAccessAndCSRF(t *testing.T) {
	h, a := startHubBehindAccess(t)
	now := h.clock.t
	if code, page := do(t, noRedirects(), http.MethodGet, h.url+"/", nil); code != http.StatusUnauthorized || !strings.Contains(page, "Cloudflare Access") {
		t.Errorf("the list without an Access token: %d", code)
	}
	if code, _ := do(t, noRedirects(), http.MethodPost, h.url+"/machines", url.Values{"id": {"x"}}); code != http.StatusUnauthorized {
		t.Errorf("adding without an Access token: %d", code)
	}
	good := a.token(t, now, nil)
	code, page := do(t, as(good), http.MethodGet, h.url+"/", nil)
	if code != http.StatusOK || !strings.Contains(page, "vincent@example.com") || !strings.Contains(page, "/cdn-cgi/access/logout") {
		t.Errorf("the list with an Access token: %d\n%s", code, page)
	}
	if code, _ := do(t, as(good), http.MethodPost, h.url+"/machines", url.Values{"id": {"x"}}); code != http.StatusForbidden {
		t.Errorf("adding without the CSRF token: %d", code)
	}
	id := identity{Email: "vincent@example.com", Subject: "user-1"}
	if code, _ := do(t, as(good), http.MethodPost, h.url+"/machines", url.Values{"id": {"x"}, "csrf": {h.srv.csrfToken(id)}}); code != http.StatusOK {
		t.Errorf("adding with the CSRF token: %d", code)
	}
	// Cloudflare may issue a new token while the form is open.
	later := a.token(t, now.Add(time.Minute), nil)
	if code, _ := do(t, as(later), http.MethodPost, h.url+"/machines", url.Values{"id": {"y"}, "csrf": {h.srv.csrfToken(id)}}); code != http.StatusOK {
		t.Errorf("a form after Cloudflare renewed the token: %d", code)
	}
	luca := a.token(t, now, map[string]any{"email": "luca@example.com", "sub": "user-2"})
	if code, _ := do(t, as(luca), http.MethodPost, h.url+"/machines", url.Values{"id": {"z"}, "csrf": {h.srv.csrfToken(id)}}); code != http.StatusForbidden {
		t.Errorf("another person's form token: %d", code)
	}

	// A browser sends the page's origin with a form, unless the referrer policy is no-referrer,
	// when it sends "Origin: null".
	if code, _ := do(t, asFrom(good, h.url), http.MethodPost, h.url+"/machines", url.Values{"id": {"from-browser"}, "csrf": {h.srv.csrfToken(id)}}); code != http.StatusOK {
		t.Errorf("a form from the hub's own page: %d", code)
	}
	if code, _ := do(t, asFrom(good, "https://evil.example"), http.MethodPost, h.url+"/machines", url.Values{"id": {"evil"}, "csrf": {h.srv.csrfToken(id)}}); code != http.StatusForbidden {
		t.Errorf("a form from another site: %d", code)
	}
	resp, err := http.Get(h.url + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if p := resp.Header.Get("Referrer-Policy"); p == "no-referrer" || p == "" {
		t.Errorf("Referrer-Policy %q makes browsers send Origin: null with every form", p)
	}

	refused := map[string]string{
		"another application": a.token(t, now, map[string]any{"aud": []string{"0000"}}),
		"another team":        a.token(t, now, map[string]any{"iss": "https://other.cloudflareaccess.com"}),
		"expired":             a.token(t, now.Add(-48*time.Hour), nil),
		"not valid yet":       a.token(t, now, map[string]any{"nbf": now.Add(time.Hour).Unix()}),
		"a service token":     a.token(t, now, map[string]any{"email": "", "common_name": "abc.access"}),
		"tampered":            strings.Replace(good, ".", ".e30", 1),
		"no JWT":              "not-a-token",
	}
	for name, token := range refused {
		if code, _ := do(t, as(token), http.MethodGet, h.url+"/", nil); code != http.StatusForbidden {
			t.Errorf("%s: %d", name, code)
		}
	}

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	forger := &fakeAccess{team: a.team, key: other, kid: a.kid}
	if code, _ := do(t, as(forger.token(t, now, nil)), http.MethodGet, h.url+"/", nil); code != http.StatusForbidden {
		t.Errorf("signed with another key: %d", code)
	}

	// The machines' endpoints need no Access token.
	if code, _ := do(t, noRedirects(), http.MethodGet, h.url+"/healthz", nil); code != http.StatusOK {
		t.Errorf("healthz: %d", code)
	}
	if code, _ := do(t, noRedirects(), http.MethodGet, h.url+"/install/unknown", nil); code != http.StatusNotFound {
		t.Errorf("an unknown install code: %d", code)
	}
}

func TestAccessKeysRotate(t *testing.T) {
	h, a := startHubBehindAccess(t)
	now := h.clock.t
	if code, _ := do(t, as(a.token(t, now, nil)), http.MethodGet, h.url+"/", nil); code != http.StatusOK {
		t.Fatalf("first login: %d", code)
	}
	for range 3 {
		do(t, as(a.token(t, now, nil)), http.MethodGet, h.url+"/", nil)
	}
	if *a.certs != 1 {
		t.Errorf("fetched the keys %d times for one key", *a.certs)
	}

	// Cloudflare rotates its key: a token with the new kid makes the hub fetch the keys again.
	newKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a.key, a.kid = newKey, "k2"
	if code, _ := do(t, as(a.token(t, now, nil)), http.MethodGet, h.url+"/", nil); code != http.StatusForbidden {
		t.Errorf("a new key right after a fetch: %d", code)
	}
	h.clock.t = now.Add(keysRetry)
	if code, _ := do(t, as(a.token(t, h.clock.t, nil)), http.MethodGet, h.url+"/", nil); code != http.StatusOK {
		t.Errorf("a new key after the retry wait: %d", code)
	}
	if *a.certs != 2 {
		t.Errorf("fetched the keys %d times", *a.certs)
	}
}

func TestStoreKeepsMachinesAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(Machine{ID: "laptop", CreatedBy: "vincent"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(Machine{ID: "laptop"}); err != ErrMachineExists { //nolint:errorlint // Add returns the sentinel itself.
		t.Errorf("a second laptop: %v", err)
	}
	again, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := again.Machine("laptop"); !ok || m.CreatedBy != "vincent" {
		t.Errorf("after reopening: %+v %v", m, ok)
	}
}

func TestAssess(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	off := false
	cases := []struct {
		name   string
		change func(*status.Status)
		at     time.Time
		want   Health
		issue  string
	}{
		{"ok", nil, now, Healthy, ""},
		{"conflict", func(s *status.Status) {
			s.Sync.State = state.SyncConflict
			s.Sync.Reason = &state.Reason{Code: state.ReasonConflict, Message: "skills/review/SKILL.md"}
		}, now, Failing, "conflict: skills/review/SKILL.md"},
		{"apply failed", func(s *status.Status) { s.Apply.State, s.Apply.Failed = status.ApplyFailed, []string{"mise"} }, now, Failing, "apply failed: mise"},
		{"timer off", func(s *status.Status) { s.Timer.State = status.TimerOff }, now, NeedsAttention, "scheduled sync is off"},
		{"linger off", func(s *status.Status) { s.Timer.Linger = &off }, now, NeedsAttention, "linger"},
		{"extension", func(s *status.Status) {
			s.Extensions.Failed = []status.ExtensionFailure{{Name: "logins", Event: report.Sync, Error: "codex is not logged in"}}
		}, now, NeedsAttention, "codex is not logged in"},
		{"in the way", func(s *status.Status) { s.Apply.InTheWay = []string{"/home/v/.gitconfig"} }, now, NeedsAttention, ".gitconfig"},
		{"silent", nil, now.Add(3*time.Hour + time.Minute), Silent, "no report for 3 hours"},
		{"failing comes first", func(s *status.Status) {
			s.Timer.State = status.TimerOff
			s.Sync.State = state.SyncError
		}, now, Failing, "sync failed"},
	}
	for _, c := range cases {
		m := Machine{ID: "m", Last: &Received{At: now, Body: statusBody(t, "m", c.change)}}
		a := Assess(m, c.at)
		if a.Health != c.want || (c.issue != "" && !strings.Contains(a.Summary(), c.issue)) {
			t.Errorf("%s: got %s %q", c.name, a.Health, a.Issues)
		}
	}
	if a := Assess(Machine{ID: "new"}, now); a.Health != Waiting {
		t.Errorf("a new machine: %s", a.Health)
	}
}

func TestConfig(t *testing.T) {
	env := func(vars map[string]string) func(string) string { return func(k string) string { return vars[k] } }
	_, err := LoadConfig(env(map[string]string{}))
	for _, want := range []string{"AQT_RIG_HUB_PUBLIC_URL", "AQT_RIG_HUB_CONFIG_REPO", "AQT_RIG_HUB_ACCESS_TEAM", "AQT_RIG_HUB_ACCESS_AUD"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s not named: %v", want, err)
		}
	}
	_, err = LoadConfig(env(map[string]string{
		"AQT_RIG_HUB_PUBLIC_URL": "https://rig.example", "AQT_RIG_HUB_CONFIG_REPO": "https://x/rig.git", "AQT_RIG_HUB_NO_LOGIN": "1",
	}))
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Errorf("no login on every address: %v", err)
	}
	for _, team := range []string{"acme", "acme.cloudflareaccess.com", "https://acme.cloudflareaccess.com/"} {
		c, err := LoadConfig(env(map[string]string{
			"AQT_RIG_HUB_PUBLIC_URL": "https://rig.example/", "AQT_RIG_HUB_CONFIG_REPO": "https://x/rig.git",
			"AQT_RIG_HUB_ACCESS_TEAM": team, "AQT_RIG_HUB_ACCESS_AUD": testAUD,
		}))
		if err != nil || c.PublicURL != "https://rig.example" || c.Access.Team != "https://acme.cloudflareaccess.com" {
			t.Errorf("team %q: %+v %v", team, c.Access, err)
		}
	}
	if _, err := LoadConfig(env(map[string]string{"AQT_RIG_HUB_ACCESS_TEAM": "http://acme.example", "AQT_RIG_HUB_ACCESS_AUD": "not a tag"})); err == nil ||
		!strings.Contains(err.Error(), "AQT_RIG_HUB_ACCESS_TEAM") || !strings.Contains(err.Error(), "AQT_RIG_HUB_ACCESS_AUD") {
		t.Errorf("a wrong team and tag: %v", err)
	}
	if _, err := LoadConfig(env(map[string]string{"AQT_RIG_HUB_PUBLIC_URL": "http://rig.example"})); err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Errorf("http to another machine: %v", err)
	}
	c, _ := LoadConfig(env(map[string]string{"AQT_RIG_HUB_PROFILES": " vincent-linux, vincent-mbp\nvincent-linux  vincent-devbox,,"}))
	if want := []string{"vincent-linux", "vincent-mbp", "vincent-devbox"}; !slices.Equal(c.Profiles, want) {
		t.Errorf("profiles %q, want %q", c.Profiles, want)
	}
	if _, err := LoadConfig(env(map[string]string{"AQT_RIG_HUB_PROFILES": "ok,not/a/name"})); err == nil || !strings.Contains(err.Error(), `AQT_RIG_HUB_PROFILES: "not/a/name"`) {
		t.Errorf("a wrong profile name: %v", err)
	}
}

func TestProfileDropdown(t *testing.T) {
	h := startHub(t, func(c *Config) { c.Profiles = []string{"vincent-linux", "vincent-mbp"} })
	_, page := do(t, noRedirects(), http.MethodGet, h.url+"/machines/new", nil)
	for _, want := range []string{`<select id="profile" name="profile">`, `<option value="vincent-linux">vincent-linux</option>`, `<option value="vincent-mbp">vincent-mbp</option>`, `<option value="" selected>`} {
		if !strings.Contains(page, want) {
			t.Errorf("the form lacks %s:\n%s", want, page)
		}
	}
	if strings.Contains(page, `type="text" id="profile"`) {
		t.Error("the form has a text field for the profile and a dropdown")
	}

	csrf := h.srv.csrfToken(identity{Email: "local", Subject: "local"})
	code, page := do(t, noRedirects(), http.MethodPost, h.url+"/machines", url.Values{"id": {"x"}, "profile": {"vincent-typo"}, "csrf": {csrf}})
	if code != http.StatusBadRequest || !strings.Contains(page, "Pick a profile from the list") {
		t.Errorf("a profile not in the list: %d\n%s", code, page)
	}
	// The form keeps the choice when it comes back with an error.
	code, page = do(t, noRedirects(), http.MethodPost, h.url+"/machines", url.Values{"id": {"no spaces"}, "profile": {"vincent-mbp"}, "csrf": {csrf}})
	if code != http.StatusBadRequest || !strings.Contains(page, `<option value="vincent-mbp" selected>`) {
		t.Errorf("the choice is lost: %d\n%s", code, page)
	}

	h.addMachine(t, "home-server-vincent", "vincent-linux")
	h.addMachine(t, "mbp-vincent", "")
	if m, _ := h.srv.store.Machine("home-server-vincent"); m.Profile != "vincent-linux" {
		t.Errorf("profile %q", m.Profile)
	}

	_, page = do(t, noRedirects(), http.MethodGet, startHub(t, nil).url+"/machines/new", nil)
	if !strings.Contains(page, `type="text" id="profile"`) || strings.Contains(page, "<select") {
		t.Errorf("without AQT_RIG_HUB_PROFILES the form has no text field:\n%s", page)
	}
}
