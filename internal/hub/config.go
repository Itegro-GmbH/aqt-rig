package hub

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// DefaultAqtRigVersion is the aqt-rig release the install script installs unless
// AQT_RIG_HUB_AQT_RIG_VERSION names another.
const DefaultAqtRigVersion = "0.3.1"

const defaultReleases = "https://github.com/Aquitano/aqt-rig/releases/download"

var version = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$`)

// Config is everything the hub reads from its environment.
type Config struct {
	Addr    string
	DataDir string
	// PublicURL is where people and machines reach the hub, without a trailing slash.
	PublicURL string
	// ConfigRepo is the git URL of the config repo the install script runs init with.
	ConfigRepo    string
	AqtRigVersion string
	// Releases is the URL the release archives are under, one folder per v<version>.
	Releases string
	GitHub   GitHub
	// NoLogin lets anyone who reaches the hub use it. Only for trying the hub on this machine.
	NoLogin bool
}

// GitHub is the OAuth app people log in with, and who may.
type GitHub struct {
	ClientID     string
	ClientSecret string
	// Org lets in every active member of this organization.
	Org string
	// Users lets in these logins, compared without case.
	Users []string
	// The URLs tests replace.
	AuthorizeURL string
	TokenURL     string
	APIURL       string
}

// LoadConfig reads the AQT_RIG_HUB_* variables and lists every problem at once.
func LoadConfig(getenv func(string) string) (Config, error) {
	get := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv("AQT_RIG_HUB_" + key)); v != "" {
			return v
		}
		return fallback
	}
	c := Config{
		Addr:          get("ADDR", ":8080"),
		DataDir:       get("DATA", "/data"),
		PublicURL:     strings.TrimRight(get("PUBLIC_URL", ""), "/"),
		ConfigRepo:    get("CONFIG_REPO", ""),
		AqtRigVersion: strings.TrimPrefix(get("AQT_RIG_VERSION", DefaultAqtRigVersion), "v"),
		Releases:      strings.TrimRight(get("RELEASES", defaultReleases), "/"),
		NoLogin:       get("NO_LOGIN", "") == "1",
		//nolint:gosec // The secret comes from the environment; the literals are GitHub's public endpoints.
		GitHub: GitHub{
			ClientID:     get("GITHUB_CLIENT_ID", ""),
			ClientSecret: get("GITHUB_CLIENT_SECRET", ""),
			Org:          get("GITHUB_ORG", ""),
			Users:        splitList(get("GITHUB_USERS", "")),
			AuthorizeURL: "https://github.com/login/oauth/authorize",
			TokenURL:     "https://github.com/login/oauth/access_token",
			APIURL:       "https://api.github.com",
		},
	}
	return c, c.check()
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		out = append(out, strings.ToLower(f))
	}
	return out
}

func (c Config) check() error {
	var problems []error
	add := func(format string, args ...any) { problems = append(problems, fmt.Errorf(format, args...)) }
	if err := checkPublicURL(c.PublicURL); err != nil {
		add("AQT_RIG_HUB_PUBLIC_URL: %w", err)
	}
	if c.ConfigRepo == "" {
		add("AQT_RIG_HUB_CONFIG_REPO: name the git URL of the config repo, such as https://github.com/acme/rig.git")
	}
	if !version.MatchString(c.AqtRigVersion) {
		add("AQT_RIG_HUB_AQT_RIG_VERSION: %q is not a release version such as %s", c.AqtRigVersion, DefaultAqtRigVersion)
	}
	if !strings.HasPrefix(c.Releases, "https://") {
		add("AQT_RIG_HUB_RELEASES: %q is not an https URL", c.Releases)
	}
	if c.NoLogin {
		if !loopback(c.Addr) {
			add("AQT_RIG_HUB_NO_LOGIN=1 lets anyone in, so AQT_RIG_HUB_ADDR must be a loopback address such as 127.0.0.1:8080, not %q", c.Addr)
		}
	} else {
		if c.GitHub.ClientID == "" || c.GitHub.ClientSecret == "" {
			add("AQT_RIG_HUB_GITHUB_CLIENT_ID and AQT_RIG_HUB_GITHUB_CLIENT_SECRET: set both, from a GitHub OAuth app whose callback URL is %s/auth/callback", c.PublicURL)
		}
		if c.GitHub.Org == "" && len(c.GitHub.Users) == 0 {
			add("AQT_RIG_HUB_GITHUB_ORG or AQT_RIG_HUB_GITHUB_USERS: name who may log in, or every GitHub account could")
		}
	}
	return errors.Join(problems...)
}

func checkPublicURL(raw string) error {
	if raw == "" {
		return errors.New("name the URL the hub is reached at, such as https://hub.example")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return fmt.Errorf("%q is not a URL such as https://hub.example", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if host := u.Hostname(); host == "localhost" || isLoopbackIP(host) {
			return nil
		}
	}
	return fmt.Errorf("%q must be https, since aqt-rig reports only over https to another machine", raw)
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return host == "localhost" || isLoopbackIP(host)
}

func isLoopbackIP(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// secure is whether cookies may only travel over https.
func (c Config) secure() bool {
	return strings.HasPrefix(c.PublicURL, "https://")
}
