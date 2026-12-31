package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/zekihan/git-mirrorer/internal/cache"
	"github.com/zekihan/git-mirrorer/internal/git"
	"github.com/zekihan/git-mirrorer/internal/safepath"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Cache            cache.Limits  `yaml:"cache"`
	StateDir         string        `yaml:"stateDir"`
	Concurrency      int           `yaml:"concurrency"`
	OperationTimeout time.Duration `yaml:"operationTimeout"`
	RunTimeout       time.Duration `yaml:"runTimeout"`
	ConnectRetry     time.Duration `yaml:"connectRetry"`
	TransientRetry   time.Duration `yaml:"transientRetry"`
	LogLevel         string        `yaml:"logLevel"`
	Repositories     []Repository  `yaml:"repositories"`
	localPaths       map[string]*safepath.Snapshot
}

type Repository struct {
	Name         string        `yaml:"name"`
	Source       string        `yaml:"source"`
	LFS          bool          `yaml:"lfs"`
	Destinations []Destination `yaml:"destinations"`
}

type Destination struct {
	RefMappings       []git.RefMapping `yaml:"refMappings"`
	Name              string           `yaml:"name"`
	URL               string           `yaml:"url"`
	Atomic            *bool            `yaml:"atomic"`
	TrustedLocalHooks bool             `yaml:"trustedLocalHooks"`
}

func (d Destination) AtomicEnabled() bool { return d.Atomic == nil || *d.Atomic }

func Load(filename string) (Config, error) {
	file, err := os.Open(filename)
	if err != nil {
		return Config{}, fmt.Errorf("open configuration: %w", err)
	}
	defer file.Close()
	base, _ := filepath.Split(filename)
	return Decode(file, base)
}

func Decode(reader io.Reader, base string) (Config, error) {
	cfg := Config{Cache: cache.DefaultLimits(), StateDir: ".git-mirrorer", Concurrency: 4, OperationTimeout: 10 * time.Minute, ConnectRetry: 3 * time.Minute, TransientRetry: 2 * time.Minute, LogLevel: "info"}
	decoder := yaml.NewDecoder(reader)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		// YAML errors may include a scalar containing a credential. Do not echo them.
		return Config{}, errors.New("invalid YAML: check syntax, field names, duplicate keys, and value types")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("configuration must contain exactly one YAML document")
	}
	if err := cfg.validate(base); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validName(name string) bool {
	return name != "" && strings.TrimSpace(name) == name && !strings.ContainsFunc(name, unicode.IsControl)
}

func (c *Config) validate(base string) error {
	if err := c.Cache.Validate(); err != nil {
		return err
	}
	if c.Concurrency < 1 || c.OperationTimeout <= 0 || c.RunTimeout < 0 || c.ConnectRetry < 0 || c.TransientRetry < 0 {
		return errors.New("concurrency and operationTimeout must be positive; runTimeout, connectRetry and transientRetry must be nonnegative")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return errors.New("logLevel must be debug, info, warn, or error")
	}
	if strings.TrimSpace(c.StateDir) == "" || strings.ContainsFunc(c.StateDir, unicode.IsControl) {
		return errors.New("stateDir must be a nonempty filesystem path")
	}
	var err error
	c.StateDir, err = resolvePath(base, c.StateDir)
	if err != nil {
		return errors.New("cannot resolve stateDir")
	}
	if len(c.Repositories) == 0 {
		return errors.New("repositories must not be empty")
	}
	c.localPaths = make(map[string]*safepath.Snapshot)
	names, sources, destinations := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := range c.Repositories {
		repo := &c.Repositories[i]
		field := fmt.Sprintf("repositories[%d]", i)
		if !validName(repo.Name) || names[repo.Name] {
			return fmt.Errorf("%s.name must be nonempty and unique, without surrounding whitespace or control characters", field)
		}
		names[repo.Name] = true
		repo.Source, err = c.address(base, repo.Source)
		if err != nil {
			return fmt.Errorf("%s.source: %w", field, err)
		}
		sourceIdentity, err := c.repositoryIdentity(repo.Source)
		if err != nil {
			return fmt.Errorf("%s.source: %w", field, err)
		}
		if sources[sourceIdentity] {
			return fmt.Errorf("%s.source duplicates another source; combine its destinations", field)
		}
		sources[sourceIdentity] = true
		if len(repo.Destinations) == 0 {
			return fmt.Errorf("%s.destinations must not be empty", field)
		}
		destNames := map[string]bool{}
		for j := range repo.Destinations {
			dest := &repo.Destinations[j]
			if !validName(dest.Name) || destNames[dest.Name] {
				return fmt.Errorf("%s.destinations[%d].name must be nonempty and unique, without surrounding whitespace or control characters", field, j)
			}
			destNames[dest.Name] = true
			if err := git.ValidateRefMappings(dest.RefMappings); err != nil {
				return fmt.Errorf("%s.destinations[%d]: %w", field, j, err)
			}
			dest.URL, err = c.address(base, dest.URL)
			if err != nil {
				return fmt.Errorf("%s.destinations[%d].url: %w", field, j, err)
			}
			if dest.TrustedLocalHooks && !filepath.IsAbs(dest.URL) {
				return fmt.Errorf("%s.destinations[%d].trustedLocalHooks requires a local destination", field, j)
			}
			destinationIdentity, err := c.repositoryIdentity(dest.URL)
			if err != nil {
				return fmt.Errorf("%s.destinations[%d].url: %w", field, j, err)
			}
			if destinations[destinationIdentity] {
				return fmt.Errorf("%s.destinations[%d].url is already owned by a destination", field, j)
			}
			destinations[destinationIdentity] = true
		}
	}
	for source := range sources {
		if destinations[source] {
			return errors.New("a destination is also a configured source; self-mirroring, chains, and cycles are unsupported")
		}
	}
	return nil
}

// Compare the shared Git directory without changing the transport path. Linked
// worktrees use a .git file and a relative commondir file to locate shared refs.
// Offline validation never invokes Git or loads repository configuration.
func (c Config) repositoryIdentity(address string) (string, error) {
	if !filepath.IsAbs(address) {
		return address, nil
	}
	gitdir, err := gitDirectory(address, ".git", "gitdir: ")
	if err != nil {
		return "", err
	}
	common, err := gitDirectory(gitdir, "commondir", "")
	if err != nil {
		return "", err
	}
	if common != address && c.overlapsStateDir(common) {
		return "", errors.New("repository path overlaps stateDir")
	}
	return common, nil
}

func gitDirectory(base, name, prefix string) (string, error) {
	path := filepath.Join(base, name)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return base, nil
	}
	invalid := errors.New("cannot inspect local repository identity")
	if err != nil {
		return "", invalid
	}
	if name == ".git" && info.IsDir() {
		return resolvePath("", path)
	}
	if !info.Mode().IsRegular() {
		return "", invalid
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", invalid
	}
	defer file.Close()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit {
		return "", invalid
	}
	dir, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), prefix)
	if !ok || dir == "" || strings.ContainsFunc(dir, unicode.IsControl) {
		return "", invalid
	}
	return resolvePath(base, dir)
}

func (c Config) CheckLocalPath(address string) error {
	if snapshot := c.localPaths[address]; snapshot != nil {
		return snapshot.Check()
	}
	if filepath.IsAbs(address) {
		_, err := safepath.Capture(address)
		return err
	}
	return nil
}

func (c Config) address(base, value string) (string, error) {
	address, local, err := Address(base, value)
	if err != nil {
		return "", err
	}
	if local && c.overlapsStateDir(address) {
		return "", errors.New("repository path overlaps stateDir")
	}
	if local {
		snapshot, err := safepath.Capture(address)
		if err != nil {
			return "", fmt.Errorf("untrusted local repository path: %w", err)
		}
		c.localPaths[address] = snapshot
	}
	return address, nil
}

func (c Config) overlapsStateDir(path string) bool {
	return within(path, c.StateDir) || within(c.StateDir, path)
}

func within(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Address returns a conservative identity that is also a usable Git address.
func Address(base, value string) (string, bool, error) {
	if value == "" || strings.TrimSpace(value) != value || strings.HasPrefix(value, "-") || strings.ContainsFunc(value, unicode.IsControl) {
		return "", false, errors.New("address is empty, option-like, or contains invalid whitespace")
	}
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", false, errors.New("invalid URL or forbidden query/fragment")
		}
		if strings.ContainsFunc(u.Path, unicode.IsControl) || (u.User != nil && strings.ContainsFunc(u.User.Username(), unicode.IsControl)) {
			return "", false, errors.New("URL contains encoded control characters")
		}
		u.Scheme = strings.ToLower(u.Scheme)
		if u.User != nil {
			if _, password := u.User.Password(); password || u.Scheme != "ssh" {
				return "", false, errors.New("embedded credentials are forbidden; use SSH or a credential helper")
			}
		}
		switch u.Scheme {
		case "file":
			if u.Host != "" && u.Host != "localhost" || !filepath.IsAbs(u.Path) {
				return "", false, errors.New("file URL must identify an absolute local path")
			}
			path, err := resolvePath(base, u.Path)
			return path, true, err
		case "ssh", "https":
			if u.Hostname() == "" || u.Path == "" || u.Path == "/" || strings.HasPrefix(u.Host, "-") {
				return "", false, errors.New("URL must contain a host and repository path")
			}
			u.Host = strings.ToLower(u.Host)
			return u.String(), false, nil
		default:
			return "", false, errors.New("unsupported URL scheme")
		}
	}
	// A colon before any slash denotes SCP-style SSH, except for explicit paths.
	colon, slash := strings.IndexByte(value, ':'), strings.IndexByte(value, '/')
	// Only brackets before the first colon can delimit an IPv6 host. Brackets
	// after that separator belong to the repository path.
	if bracket := strings.IndexByte(value, '['); colon >= 0 && bracket >= 0 && bracket < colon && (slash < 0 || bracket < slash) {
		end := strings.IndexByte(value, ']')
		if end < bracket || end+1 >= len(value) || value[end+1] != ':' {
			return "", false, errors.New("invalid bracketed SCP-style SSH address")
		}
		colon = end + 1
	}
	if colon >= 0 && (slash < 0 || colon < slash) {
		host, path := value[:colon], value[colon+1:]
		if host == "" || path == "" || strings.HasPrefix(path, ":") || strings.ContainsAny(host, " ?#\\") || strings.Count(host, "@") > 1 {
			return "", false, errors.New("invalid SCP-style SSH address")
		}
		user, hostname := "", host
		if at := strings.IndexByte(host, '@'); at >= 0 {
			user, hostname = host[:at+1], host[at+1:]
		}
		if hostname == "" || strings.HasPrefix(hostname, "-") || user == "@" {
			return "", false, errors.New("invalid SSH host or username")
		}
		return user + strings.ToLower(hostname) + ":" + path, false, nil
	}
	path, err := resolvePath(base, value)
	return path, true, err
}

// Resolve existing ancestors as well, so a not-yet-created child of a symlink is normalized.
func resolvePath(base, value string) (string, error) {
	const separator = string(filepath.Separator)
	// Follow symlinks before cleaning any parent-directory components.
	if base != "" && !filepath.IsAbs(value) {
		value = base + separator + value
	}
	if !filepath.IsAbs(value) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		value = cwd + separator + value
	}
	ancestor := value
	var suffix []string
	for ancestor != "" {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
		parent, name := filepath.Split(strings.TrimRight(ancestor, separator))
		if name == ".." {
			// A missing prefix cannot be traversed to reach its parent.
			break
		}
		suffix = append(suffix, name)
		ancestor = parent
	}
	return "", errors.New("cannot resolve filesystem path")
}
