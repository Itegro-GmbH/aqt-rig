package hub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Aquitano/aqt-rig/internal/config"
	"github.com/Aquitano/aqt-rig/internal/rigts"
)

const (
	// profilesFresh is how long the hub uses the profiles it read before it reads the repo again.
	profilesFresh = time.Minute
	// profilesTimeout bounds one read, fetching the repo and building its rig.ts, so that the form
	// that waits for it answers within the server's write timeout.
	profilesTimeout = 20 * time.Second
	// checkoutDir is the hub's checkout of the config repo, in the data folder.
	checkoutDir = "config-repo"
	// deployKeyFile is the SSH key the hub reads a private config repo with, in the data folder.
	deployKeyFile = "deploy_key"
)

// profileChoice is a profile of the config repo, as the Add machine form offers it.
type profileChoice struct {
	Name, OS string
}

// profileList is what the hub knows of the config repo's profiles.
type profileList struct {
	Choices []profileChoice
	// Defaults names the profile of each OS that a machine without one gets, such as
	// "linux: vincent-linux, mac: vincent-mbp".
	Defaults string
	// ReadAt is when the hub last read the profiles; zero when it never could.
	ReadAt time.Time
	// Problem is why the last read failed, empty when it worked.
	Problem string
}

func (l profileList) has(name string) bool {
	return slices.ContainsFunc(l.Choices, func(c profileChoice) bool { return c.Name == name })
}

// profileReader keeps a checkout of the config repo in the data folder and reads the profiles of
// its rig.ts, with aqt-rig's own engine. It fetches the repo anonymously first, and over SSH with
// its deploy key when that fails, so a private repo needs only the key added to it, read-only.
type profileReader struct {
	repo    string
	dataDir string
	log     *slog.Logger
	now     func() time.Time
	// PublicKey is the deploy key's public half, in authorized_keys form.
	PublicKey string

	reading sync.Mutex // one read at a time

	mu      sync.Mutex
	list    profileList
	triedAt time.Time
}

func newProfileReader(repo, dataDir string, log *slog.Logger, now func() time.Time) (*profileReader, error) {
	pub, err := loadDeployKey(dataDir)
	if err != nil {
		return nil, err
	}
	return &profileReader{repo: repo, dataDir: dataDir, log: log, now: now, PublicKey: pub}, nil
}

// cached returns what the last read found, without reading the repo.
func (p *profileReader) cached() profileList {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.list
}

// current reads the repo again when the last read is older than profilesFresh, and returns the
// profiles. A failed read keeps the profiles of the last read that worked.
func (p *profileReader) current(ctx context.Context) profileList {
	p.reading.Lock()
	defer p.reading.Unlock()
	p.mu.Lock()
	fresh := !p.triedAt.IsZero() && p.now().Sub(p.triedAt) < profilesFresh
	p.mu.Unlock()
	if !fresh {
		p.refresh(ctx)
	}
	return p.cached()
}

func (p *profileReader) refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, profilesTimeout)
	defer cancel()
	read, err := p.read(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.triedAt = p.now()
	if err != nil {
		p.list.Problem = err.Error()
		p.log.Warn("read the profiles of the config repo", "error", err)
		return
	}
	read.ReadAt = p.triedAt
	p.list = read
}

func (p *profileReader) read(ctx context.Context) (profileList, error) {
	dir := filepath.Join(p.dataDir, checkoutDir)
	if err := p.fetch(ctx, dir); err != nil {
		return profileList{}, err
	}
	if _, err := (rigts.Runtime{Home: p.dataDir}).Build(ctx, dir); err != nil {
		return profileList{}, fmt.Errorf("build rig.ts: %w", err)
	}
	profiles, err := config.LoadProfiles(dir)
	if err != nil {
		return profileList{}, fmt.Errorf("read the profiles: %w", err)
	}
	var list profileList
	for _, name := range slices.Sorted(maps.Keys(profiles.Named)) {
		list.Choices = append(list.Choices, profileChoice{Name: name, OS: string(profiles.Named[name].OS)})
	}
	var defaults []string
	for _, system := range slices.Sorted(maps.Keys(profiles.Default)) {
		defaults = append(defaults, string(system)+": "+profiles.Default[system])
	}
	list.Defaults = strings.Join(defaults, ", ")
	return list, nil
}

// fetch makes dir the tip of the config repo's default branch.
func (p *profileReader) fetch(ctx context.Context, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create the checkout: %w", err)
		}
		if err := p.git(ctx, dir, "init", "-q"); err != nil {
			return err
		}
	}
	// The error of the last source is the one to show: a private repo always refuses the first.
	var err error
	for _, source := range repoSources(p.repo) {
		if err = p.git(ctx, dir, "fetch", "-q", "--depth", "1", "--no-tags", source, "HEAD"); err == nil {
			if err := p.git(ctx, dir, "reset", "-q", "--hard", "FETCH_HEAD"); err != nil {
				return err
			}
			return p.git(ctx, dir, "clean", "-q", "-ffdx")
		}
	}
	return err
}

func (p *profileReader) git(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	key := filepath.ToSlash(filepath.Join(p.dataDir, deployKeyFile))
	hosts := filepath.ToSlash(filepath.Join(p.dataDir, "known_hosts"))
	cmd.Env = append(os.Environ(),
		"HOME="+p.dataDir,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"LC_ALL=C",
		// The first connection learns the host's key, and every later one checks it.
		"GIT_SSH_COMMAND=ssh -i '"+key+"' -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile='"+hosts+"'",
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("git %s: %w", args[0], ctx.Err())
		}
		return fmt.Errorf("git %s: %s", args[0], firstLine(out.String(), err))
	}
	return nil
}

// firstLine is the first line of git's output that says what failed: ssh's "Permission denied
// (publickey)" rather than git's advice after it.
func firstLine(text string, err error) string {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "Warning: Permanently added") {
			return line
		}
	}
	return err.Error()
}

// repoSources are the URLs the hub fetches the config repo from, in order: an https URL as it is,
// with no login, and then over SSH with the deploy key, since a private repo refuses the first.
func repoSources(repo string) []string {
	u, err := url.Parse(repo)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return []string{repo}
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git") + ".git"
	return []string{repo, "ssh://git@" + u.Hostname() + "/" + path}
}

// loadDeployKey returns the public half of the hub's deploy key, and makes the key on first start.
func loadDeployKey(dir string) (string, error) {
	path := filepath.Join(dir, deployKeyFile)
	if raw, err := os.ReadFile(path + ".pub"); err == nil {
		return strings.TrimSpace(string(raw)), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read the deploy key: %w", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("make the deploy key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "aqt-rig-hub")
	if err != nil {
		return "", fmt.Errorf("make the deploy key: %w", err)
	}
	public, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("make the deploy key: %w", err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))) + " aqt-rig-hub"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create the data folder: %w", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return "", fmt.Errorf("write the deploy key: %w", err)
	}
	if err := os.WriteFile(path+".pub", []byte(line+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write the deploy key: %w", err)
	}
	return line, nil
}
