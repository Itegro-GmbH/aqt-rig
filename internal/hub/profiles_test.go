package hub

import (
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aquitano/aqt-rig/internal/rigts"
)

// TestMain is also the child that builds rig.ts, since the hub starts this test binary again.
func TestMain(m *testing.M) {
	code, child := rigts.Child(os.Args[1:], os.Stdout, os.Stderr)
	if !child {
		code = m.Run()
	}
	os.Exit(code) //nolint:forbidigo // A test binary has no main to return the code to.
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example", "-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeFile(t *testing.T, root, path, text string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// configRepo makes a git repo whose rig.ts declares profiles, one per name and OS pair.
func configRepo(t *testing.T, profiles ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := filepath.Join(t.TempDir(), "rig")
	writeFile(t, root, "rig.yaml", "")
	writeFile(t, root, ".gitignore", ".rig/\n")
	writeFile(t, root, "base/a", "")
	writeFile(t, root, "base/rig.ts", "import { module } from \"../.rig/aqt-rig.ts\";\n\nexport const base = module(import.meta, { link: { \"~/.a\": \"a\" } });\n")
	gitIn(t, root, "init", "-q", "-b", "main")
	setProfiles(t, root, profiles...)
	return root
}

func setProfiles(t *testing.T, root string, profiles ...string) {
	t.Helper()
	var named []string
	for i := 0; i+1 < len(profiles); i += 2 {
		named = append(named, `"`+profiles[i]+`": { os: "`+profiles[i+1]+`", use: [base] }`)
	}
	writeFile(t, root, "rig.ts", "import { rig } from \"./.rig/aqt-rig.ts\";\nimport { base } from \"./base/rig.ts\";\n\n"+
		"export default rig({ profiles: { "+strings.Join(named, ", ")+" }, default: { linux: \""+profiles[0]+"\" } });\n")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "profiles")
}

func TestAddMachineOffersTheRepoProfiles(t *testing.T) {
	repo := configRepo(t, "vincent-linux", "linux", "vincent-mbp", "mac")
	h := startHub(t, func(c *Config) { c.ConfigRepo = repo })
	_, page := do(t, noRedirects(), http.MethodGet, h.url+"/machines/new", nil)
	for _, want := range []string{
		`<select id="profile" name="profile">`,
		`<option value="" selected>The default for the machine's OS (linux: vincent-linux)</option>`,
		`<option value="vincent-linux">vincent-linux · linux</option>`,
		`<option value="vincent-mbp">vincent-mbp · mac</option>`,
		"ssh-ed25519 ",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the form lacks %s:\n%s", want, page)
		}
	}
	if strings.Contains(page, `type="text" id="profile"`) {
		t.Error("the form has a text field for the profile and a dropdown")
	}

	csrf := h.srv.csrfToken(identity{Email: "local", Subject: "local"})
	code, page := do(t, noRedirects(), http.MethodPost, h.url+"/machines", url.Values{"id": {"x"}, "profile": {"vincent-typo"}, "csrf": {csrf}})
	if code != http.StatusBadRequest || !strings.Contains(page, "no profile vincent-typo") {
		t.Errorf("a profile the repo lacks: %d\n%s", code, page)
	}
	code, page = do(t, noRedirects(), http.MethodPost, h.url+"/machines", url.Values{"id": {"no spaces"}, "profile": {"vincent-mbp"}, "csrf": {csrf}})
	if code != http.StatusBadRequest || !strings.Contains(page, `<option value="vincent-mbp" selected>`) {
		t.Errorf("the form loses the choice after an error: %d\n%s", code, page)
	}
	h.addMachine(t, "home-server-vincent", "vincent-linux")
	if m, _ := h.srv.store.Machine("home-server-vincent"); m.Profile != "vincent-linux" {
		t.Errorf("profile %q", m.Profile)
	}

	// A new profile in the repo shows once the list is a minute old.
	setProfiles(t, repo, "vincent-linux", "linux", "vincent-devbox", "linux")
	_, page = do(t, noRedirects(), http.MethodGet, h.url+"/machines/new", nil)
	if strings.Contains(page, "vincent-devbox") {
		t.Error("the hub read the repo again within a minute")
	}
	h.clock.t = h.clock.t.Add(profilesFresh)
	_, page = do(t, noRedirects(), http.MethodGet, h.url+"/machines/new", nil)
	if !strings.Contains(page, `<option value="vincent-devbox">`) || strings.Contains(page, "vincent-mbp") {
		t.Errorf("the form does not show the repo's new profiles:\n%s", page)
	}

	// When the repo cannot be read, the form keeps the profiles it read and says why.
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	h.clock.t = h.clock.t.Add(profilesFresh)
	_, page = do(t, noRedirects(), http.MethodGet, h.url+"/machines/new", nil)
	if !strings.Contains(page, `<option value="vincent-devbox">`) || !strings.Contains(page, "Reading it again failed: git fetch") {
		t.Errorf("a failed read:\n%s", page)
	}
}

func TestAddMachineWithoutTheRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	h := startHub(t, func(c *Config) { c.ConfigRepo = filepath.Join(t.TempDir(), "missing") })
	_, page := do(t, noRedirects(), http.MethodGet, h.url+"/machines/new", nil)
	for _, want := range []string{`type="text" id="profile"`, "The hub could not read the profiles of", "git fetch", "<details class=\"card more\" open>", "ssh-ed25519 "} {
		if !strings.Contains(page, want) {
			t.Errorf("the form lacks %s:\n%s", want, page)
		}
	}
	h.addMachine(t, "any", "some-profile")
}

func TestDeployKeyStays(t *testing.T) {
	dir := t.TempDir()
	first, err := loadDeployKey(dir)
	if err != nil || !strings.HasPrefix(first, "ssh-ed25519 ") || !strings.HasSuffix(first, " aqt-rig-hub") {
		t.Fatalf("key %q, %v", first, err)
	}
	again, err := loadDeployKey(dir)
	if err != nil || again != first {
		t.Errorf("a second start made another key: %q, %v", again, err)
	}
	if info, err := os.Stat(filepath.Join(dir, deployKeyFile)); err != nil || (info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Errorf("the private key: %v %v", info, err)
	}
}

func TestRepoSources(t *testing.T) {
	for repo, want := range map[string][]string{
		"https://github.com/Itegro-GmbH/rig.git": {"https://github.com/Itegro-GmbH/rig.git", "ssh://git@github.com/Itegro-GmbH/rig.git"},
		"https://gitlab.example/group/rig":       {"https://gitlab.example/group/rig", "ssh://git@gitlab.example/group/rig.git"},
		"git@github.com:Itegro-GmbH/rig.git":     {"git@github.com:Itegro-GmbH/rig.git"},
		"/srv/rig":                               {"/srv/rig"},
	} {
		if got := repoSources(repo); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", repo, got, want)
		}
	}
}
