package hub

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// DefaultAqtRigVersion is the aqt-rig release the install script installs unless
// AQT_RIG_HUB_AQT_RIG_VERSION names another.
const DefaultAqtRigVersion = "0.3.1"

const defaultReleases = "https://github.com/Aquitano/aqt-rig/releases/download"

var audTag = regexp.MustCompile(`^[0-9a-f]{32,128}$`)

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
	// Profiles are the config repo's profiles, offered when a machine is added. With none, the
	// form takes any name.
	Profiles []string
	// Access is the Cloudflare Access application people reach the hub's pages through.
	Access Access
	// NoLogin lets anyone who reaches the hub use it. Only for trying the hub on this machine.
	NoLogin bool
}

// Access is a Cloudflare Access application. Its policy decides who may use the hub; the hub
// checks that each request carries a token Access signed for this application.
type Access struct {
	// Team is the team domain as a URL, such as https://acme.cloudflareaccess.com.
	Team string
	// AUD is the application's Application Audience (AUD) tag.
	AUD string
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
		Profiles:      splitList(get("PROFILES", "")),
		NoLogin:       get("NO_LOGIN", "") == "1",
		Access:        Access{Team: teamURL(get("ACCESS_TEAM", "")), AUD: get("ACCESS_AUD", "")},
	}
	return c, c.check()
}

// splitList splits a list separated by commas or spaces, without empty or repeated names.
func splitList(raw string) []string {
	var out []string
	for _, name := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// teamURL makes https://acme.cloudflareaccess.com of acme, acme.cloudflareaccess.com or the URL
// itself.
func teamURL(team string) string {
	team = strings.TrimRight(team, "/")
	if team == "" || strings.Contains(team, "://") {
		return team
	}
	if !strings.Contains(team, ".") {
		team += ".cloudflareaccess.com"
	}
	return "https://" + team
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
	for _, name := range c.Profiles {
		if !profileName.MatchString(name) {
			add("AQT_RIG_HUB_PROFILES: %q is not a profile name: 1 to 64 letters, digits, dots, dashes or underscores", name)
		}
	}
	if !strings.HasPrefix(c.Releases, "https://") {
		add("AQT_RIG_HUB_RELEASES: %q is not an https URL", c.Releases)
	}
	if c.NoLogin {
		if !loopback(c.Addr) {
			add("AQT_RIG_HUB_NO_LOGIN=1 lets anyone in, so AQT_RIG_HUB_ADDR must be a loopback address such as 127.0.0.1:8080, not %q", c.Addr)
		}
	} else {
		if u, err := url.Parse(c.Access.Team); err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.RawQuery != "" {
			add("AQT_RIG_HUB_ACCESS_TEAM: name the Cloudflare Zero Trust team domain, such as acme.cloudflareaccess.com")
		}
		if !audTag.MatchString(c.Access.AUD) {
			add("AQT_RIG_HUB_ACCESS_AUD: set the Application Audience (AUD) tag of the hub's Access application, from its settings in Zero Trust")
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
