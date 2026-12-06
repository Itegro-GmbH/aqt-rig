package hub

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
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

func noRedirects(jar http.CookieJar) *http.Client {
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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
	code, page := do(t, noRedirects(nil), http.MethodPost, h.url+"/machines", url.Values{"id": {id}, "profile": {profile}, "csrf": {h.srv.csrfToken("local")}})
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

func TestPagesNeedLoginAndCSRF(t *testing.T) {
	h := startHub(t, func(c *Config) {
		c.NoLogin = false
		c.GitHub = GitHub{ClientID: "id", ClientSecret: "secret", Users: []string{"vincent"}}
	})
	client := noRedirects(nil)
	if code, page := do(t, client, http.MethodGet, h.url+"/", nil); code != http.StatusUnauthorized || !strings.Contains(page, "Log in with GitHub") {
		t.Errorf("the list without a login: %d", code)
	}
	if code, _ := do(t, client, http.MethodPost, h.url+"/machines", url.Values{"id": {"x"}}); code != http.StatusUnauthorized {
		t.Errorf("adding without a login: %d", code)
	}
	rec := httptest.NewRecorder()
	h.srv.setSession(rec, "vincent")
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(h.url)
	jar.SetCookies(u, rec.Result().Cookies())
	client = noRedirects(jar)
	if code, _ := do(t, client, http.MethodGet, h.url+"/", nil); code != http.StatusOK {
		t.Errorf("the list with a login: %d", code)
	}
	if code, _ := do(t, client, http.MethodPost, h.url+"/machines", url.Values{"id": {"x"}}); code != http.StatusForbidden {
		t.Errorf("adding without the CSRF token: %d", code)
	}
	tampered := rec.Result().Cookies()[0]
	tampered.Value = strings.Replace(tampered.Value, ".", "x.", 1)
	jar2, _ := cookiejar.New(nil)
	jar2.SetCookies(u, []*http.Cookie{tampered})
	if code, _ := do(t, noRedirects(jar2), http.MethodGet, h.url+"/", nil); code != http.StatusUnauthorized {
		t.Errorf("a tampered session: %d", code)
	}
	h.clock.t = h.clock.t.Add(sessionLength)
	if code, _ := do(t, client, http.MethodGet, h.url+"/", nil); code != http.StatusUnauthorized {
		t.Errorf("an expired session: %d", code)
	}
}

func fakeGitHub(t *testing.T, login string, orgState string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("code") != "good" || r.PostFormValue("client_secret") != "secret" {
			_, _ = io.WriteString(w, `{"error":"bad_verification_code"}`)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"gho_x"}`)
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"login": login})
	})
	mux.HandleFunc("GET /user/memberships/orgs/acme", func(w http.ResponseWriter, _ *http.Request) {
		if orgState == "" {
			http.NotFound(w, nil)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"state": orgState})
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)
	return gh
}

func loginThroughGitHub(t *testing.T, login, orgState string, users []string) (int, string) {
	t.Helper()
	gh := fakeGitHub(t, login, orgState)
	h := startHub(t, func(c *Config) {
		c.NoLogin = false
		c.GitHub = GitHub{
			ClientID: "id", ClientSecret: "secret", Org: "acme", Users: users,
			AuthorizeURL: gh.URL + "/login/oauth/authorize", TokenURL: gh.URL + "/login/oauth/access_token", APIURL: gh.URL,
		}
	})
	jar, _ := cookiejar.New(nil)
	client := noRedirects(jar)
	resp, err := client.Get(h.url + "/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	to, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if to.Query().Get("redirect_uri") != h.url+"/auth/callback" {
		t.Errorf("redirect_uri %s", to.Query().Get("redirect_uri"))
	}
	if code, _ := do(t, client, http.MethodGet, h.url+"/auth/callback?code=good&state=forged", nil); code != http.StatusBadRequest {
		t.Errorf("a forged state: %d", code)
	}
	code, _ := do(t, client, http.MethodGet, h.url+"/auth/callback?code=good&state="+url.QueryEscape(to.Query().Get("state")), nil)
	if code != http.StatusSeeOther {
		return code, ""
	}
	return do(t, client, http.MethodGet, h.url+"/", nil)
}

func TestGitHubLogin(t *testing.T) {
	if code, page := loginThroughGitHub(t, "Vincent", "", []string{"vincent"}); code != http.StatusOK || !strings.Contains(page, "Vincent") {
		t.Errorf("a listed user: %d", code)
	}
	if code, _ := loginThroughGitHub(t, "member", "active", nil); code != http.StatusOK {
		t.Errorf("an org member: %d", code)
	}
	if code, _ := loginThroughGitHub(t, "invited", "pending", nil); code != http.StatusForbidden {
		t.Errorf("a pending org member: %d", code)
	}
	if code, _ := loginThroughGitHub(t, "stranger", "", nil); code != http.StatusForbidden {
		t.Errorf("a stranger: %d", code)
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
	for _, want := range []string{"AQT_RIG_HUB_PUBLIC_URL", "AQT_RIG_HUB_CONFIG_REPO", "AQT_RIG_HUB_GITHUB_CLIENT_ID", "AQT_RIG_HUB_GITHUB_ORG"} {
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
	c, err := LoadConfig(env(map[string]string{
		"AQT_RIG_HUB_PUBLIC_URL": "https://rig.example/", "AQT_RIG_HUB_CONFIG_REPO": "https://x/rig.git",
		"AQT_RIG_HUB_GITHUB_CLIENT_ID": "a", "AQT_RIG_HUB_GITHUB_CLIENT_SECRET": "b", "AQT_RIG_HUB_GITHUB_USERS": "Vincent, luca",
	}))
	if err != nil || c.PublicURL != "https://rig.example" || len(c.GitHub.Users) != 2 || c.GitHub.Users[0] != "vincent" {
		t.Errorf("a full config: %+v %v", c, err)
	}
	if _, err := LoadConfig(env(map[string]string{"AQT_RIG_HUB_PUBLIC_URL": "http://rig.example"})); err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Errorf("http to another machine: %v", err)
	}
}
