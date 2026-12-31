package config

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/git-mirrorer/internal/testutil"
)

const validYAML = `repositories:
  - name: example
    source: ./source.git
    destinations:
      - name: backup
        url: ./backup.git
`

func TestDefaultsAndRelativePaths(t *testing.T) {
	base := canonicalTemp(t)
	cfg, err := Decode(strings.NewReader(validYAML), base)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Concurrency != 4 || cfg.OperationTimeout.String() != "10m0s" || cfg.RunTimeout != 0 || cfg.ConnectRetry != 3*time.Minute || cfg.TransientRetry != 2*time.Minute || cfg.LogLevel != "info" {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.StateDir != filepath.Join(base, ".git-mirrorer") || cfg.Repositories[0].Source != filepath.Join(base, "source.git") {
		t.Fatalf("paths: %+v", cfg)
	}
	if !cfg.Repositories[0].Destinations[0].AtomicEnabled() {
		t.Fatal("atomic default must be true")
	}
	cfg, err = Decode(strings.NewReader(validYAML+"        atomic: false\n"), base)
	if err != nil || cfg.Repositories[0].Destinations[0].AtomicEnabled() {
		t.Fatalf("explicit false: %v", err)
	}
	cfg, err = Decode(strings.NewReader("transientRetry: 0s\n"+validYAML), base)
	if err != nil || cfg.TransientRetry != 0 {
		t.Fatalf("disabled transient retry: %v, %v", cfg.TransientRetry, err)
	}
}

func TestRejectInvalidConfiguration(t *testing.T) {
	cases := map[string]string{
		"unknown":                validYAML + "schedule: 1m\n",
		"nested unknown":         validYAML + "        typo: true\n",
		"duplicate":              "concurrency: 1\nconcurrency: 2\n" + validYAML,
		"document":               validYAML + "---\n{}\n",
		"empty":                  "repositories: []\n",
		"zero workers":           "concurrency: 0\n" + validYAML,
		"timeout":                "operationTimeout: 0s\n" + validYAML,
		"negative run":           "runTimeout: -1s\n" + validYAML,
		"negative connect retry": "connectRetry: -1s\n" + validYAML,
		"negative transient":     "transientRetry: -1s\n" + validYAML,
		"level":                  "logLevel: verbose\n" + validYAML,
		"self":                   strings.ReplaceAll(validYAML, "./backup.git", "./source.git"),
		"cache overlap":          strings.ReplaceAll(validYAML, "./backup.git", "./.git-mirrorer/repos/a"),
		"missing name":           strings.ReplaceAll(validYAML, "name: example", "name: ''"),
		"duplicate source":       validYAML + "  - name: other\n    source: ./source.git\n    destinations:\n      - name: b\n        url: ./other.git\n",
		"duplicate destination":  validYAML + "  - name: other\n    source: ./other.git\n    destinations:\n      - name: b\n        url: ./backup.git\n",
		"chain":                  validYAML + "  - name: other\n    source: ./backup.git\n    destinations:\n      - name: b\n        url: ./other.git\n",
		"credential":             strings.ReplaceAll(validYAML, "./source.git", "https://user:SUPERSECRET@example.com/a"),
		"typed secret":           strings.ReplaceAll(validYAML, "./source.git", "[SUPERSECRET]"),
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(strings.NewReader(value), testutil.TempDir(t))
			if err == nil {
				t.Fatal("accepted invalid config")
			}
			if strings.Contains(err.Error(), "SUPERSECRET") {
				t.Fatalf("leaked input: %v", err)
			}
		})
	}
}

func TestAddresses(t *testing.T) {
	base := canonicalTemp(t)
	cases := []struct {
		in, want string
		local    bool
	}{
		{"git@EXAMPLE.com:Owner/repo.git", "git@example.com:Owner/repo.git", false},
		{"git@[::1]:Owner/repo.git", "git@[::1]:Owner/repo.git", false},
		{"ssh://git@EXAMPLE.com:2222/Owner/repo.git", "ssh://git@example.com:2222/Owner/repo.git", false},
		{"https://EXAMPLE.com/Owner/repo.git", "https://example.com/Owner/repo.git", false},
		{"./repo.git", filepath.Join(base, "repo.git"), true},
		{"repo[1].git", filepath.Join(base, "repo[1].git"), true},
		{"file:///tmp/repo.git", "/private/tmp/repo.git", true},
	}
	for _, tc := range cases {
		got, local, err := Address(base, tc.in)
		if tc.in == "file:///tmp/repo.git" {
			tc.want, _ = resolvePath(base, "/tmp/repo.git")
		}
		if err != nil || got != tc.want || local != tc.local {
			t.Errorf("%q => %q %v %v", tc.in, got, local, err)
		}
	}
	for _, input := range []string{"", "-evil", " user@host:a", "ext::cmd", "git://host/repo", "https://host/repo?token=secret", "https://token@host/repo", "ssh://git:secret@host/repo", "ssh://host", "host:", "@host:repo", "file://remote/path", "a\nb"} {
		if _, _, err := Address(base, input); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}

func TestSCPRepositoryPathBrackets(t *testing.T) {
	for _, address := range []string{
		"git@EXAMPLE.com:repo[1].git",
		"EXAMPLE.com:repo[1]/child.git",
		"git@[::1]:repo[1].git",
	} {
		t.Run(address, func(t *testing.T) {
			want := strings.ReplaceAll(address, "EXAMPLE.com", "example.com")
			got, local, err := Address(canonicalTemp(t), address)
			if err != nil || local || got != want {
				t.Fatalf("Address(%q) = %q, %v, %v; want %q, false, nil", address, got, local, err, want)
			}
			for _, endpoint := range []string{"./source.git", "./backup.git"} {
				input := strings.ReplaceAll(validYAML, endpoint, address)
				if _, err := Decode(strings.NewReader(input), canonicalTemp(t)); err != nil {
					t.Fatalf("configuration with %s = %q: %v", endpoint, address, err)
				}
			}
		})
	}
	for _, address := range []string{"git@[::1:repo.git", "git@[::1]repo.git", "git@[::1]:"} {
		if _, _, err := Address(canonicalTemp(t), address); err == nil {
			t.Errorf("accepted malformed bracketed host %q", address)
		}
	}
}

func TestSymlinkAncestorsAndConfigDirectory(t *testing.T) {
	base := canonicalTemp(t)
	actual := filepath.Join(base, "actual")
	if err := os.Mkdir(actual, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actual, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	got, _, err := Address(base, "link/missing/repo")
	if err != nil || got != filepath.Join(actual, "missing/repo") {
		t.Fatalf("symlink: %q %v", got, err)
	}
	filename := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(filename, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(filename)
	if err != nil || cfg.Repositories[0].Source != filepath.Join(base, "source.git") {
		t.Fatalf("load: %+v %v", cfg, err)
	}
}

func TestLocalPathsResolveSymlinkBeforeParent(t *testing.T) {
	testutil.Isolate(t)
	base := canonicalTemp(t)
	actual := filepath.Join(base, "actual")
	child := filepath.Join(actual, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{base, actual} {
		testutil.Git(t, dir, "init", "--bare", "--initial-branch=main", "source.git")
		testutil.Git(t, dir, "init", "--bare", "--initial-branch=main", "backup.git")
	}
	if err := os.WriteFile(filepath.Join(actual, "config.yaml"), []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		load func() (Config, error)
	}{
		{"paths in configuration", func() (Config, error) {
			destination := (&url.URL{Scheme: "file", Path: base + "/link/../backup.git"}).String()
			input := strings.NewReplacer("./source.git", "./link/../source.git", "./backup.git", destination).Replace(validYAML)
			return Decode(strings.NewReader("stateDir: ./link/../.git-mirrorer\n"+input), base)
		}},
		{"configuration filename", func() (Config, error) {
			return Load(base + "/link/../config.yaml")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := tc.load()
			if err != nil {
				t.Fatal(err)
			}
			repo := cfg.Repositories[0]
			if want := filepath.Join(actual, "source.git"); repo.Source != want {
				t.Errorf("source = %q, want %q", repo.Source, want)
			}
			if want := filepath.Join(actual, "backup.git"); repo.Destinations[0].URL != want {
				t.Errorf("destination = %q, want %q", repo.Destinations[0].URL, want)
			}
			if want := filepath.Join(actual, ".git-mirrorer"); cfg.StateDir != want {
				t.Errorf("stateDir = %q, want %q", cfg.StateDir, want)
			}
		})
	}
	t.Run("dangling symlink before parent", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(actual, "missing"), filepath.Join(base, "dangling")); err != nil {
			t.Fatal(err)
		}
		input := strings.Replace(validYAML, "./source.git", "./dangling/../source.git", 1)
		if _, err := Decode(strings.NewReader(input), base); err == nil {
			t.Fatal("accepted a source path through a dangling symlink")
		}
	})
}

func canonicalTemp(t *testing.T) string {
	t.Helper()
	return testutil.TempDir(t)
}

func TestLocalPathChangesAfterLoad(t *testing.T) {
	for _, endpoint := range []string{"source.git", "backup.git"} {
		for _, change := range []string{"endpoint", "ancestor", "writable ancestor", "missing endpoint"} {
			t.Run(endpoint+"/"+change, func(t *testing.T) {
				base := filepath.Join(canonicalTemp(t), "namespace")
				if err := os.Mkdir(base, 0o700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"source.git", "backup.git"} {
					if change == "missing endpoint" && name == endpoint {
						continue
					}
					if err := os.Mkdir(filepath.Join(base, name), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				cfg, err := Decode(strings.NewReader(validYAML), base)
				if err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(base, endpoint)
				switch change {
				case "endpoint":
					if err := os.Rename(target, target+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(target, 0o700); err != nil {
						t.Fatal(err)
					}
				case "ancestor":
					if err := os.Rename(base, base+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(target, 0o700); err != nil {
						t.Fatal(err)
					}
				case "writable ancestor":
					if err := os.Chmod(base, 0o777); err != nil {
						t.Fatal(err)
					}
				case "missing endpoint":
					if err := os.Mkdir(target, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := cfg.CheckLocalPath(target); err == nil {
					t.Fatal("accepted changed path")
				}
			})
		}
	}
}

func TestTrustedLocalHooksPolicy(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validYAML+"        trustedLocalHooks: true\n"), canonicalTemp(t))
	if err != nil || !cfg.Repositories[0].Destinations[0].TrustedLocalHooks {
		t.Fatalf("local opt-in: %v", err)
	}
	for _, remote := range []string{"ssh://git@example.invalid/backup.git", "https://example.invalid/backup.git"} {
		input := strings.ReplaceAll(validYAML, "./backup.git", remote)
		if _, err := Decode(strings.NewReader(input), canonicalTemp(t)); err != nil {
			t.Fatalf("remote default: %v", err)
		}
		if _, err := Decode(strings.NewReader(input+"        trustedLocalHooks: true\n"), canonicalTemp(t)); err == nil {
			t.Fatal("accepted remote-only opt-in")
		}
	}
}

func TestCachePolicyDefaultsOverridesAndValidation(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validYAML), canonicalTemp(t))
	if err != nil || cfg.Cache.SourceBytes != 5<<30 || cfg.Cache.TotalBytes != 20<<30 || cfg.Cache.SourceEntries != 250_000 || cfg.Cache.ValidationTimeout.String() != "10s" {
		t.Fatalf("cache defaults: %+v %v", cfg.Cache, err)
	}
	cfg, err = Decode(strings.NewReader("cache:\n  sourceBytes: 1024\n  validationTimeout: 50ms\n"+validYAML), canonicalTemp(t))
	if err != nil || cfg.Cache.SourceBytes != 1024 || cfg.Cache.TotalBytes != 20<<30 || cfg.Cache.ValidationTimeout.String() != "50ms" {
		t.Fatalf("cache overrides: %+v %v", cfg.Cache, err)
	}
	for _, setting := range []string{"sourceBytes: 0", "sourceEntries: -1", "totalBytes: 1", "totalEntries: 1", "totalObjects: 1", "sourceObjects: 0", "reserveBytes: 0", "validationTimeout: 0s", "unknown: 1"} {
		if _, err := Decode(strings.NewReader("cache:\n  "+setting+"\n"+validYAML), canonicalTemp(t)); err == nil {
			t.Errorf("accepted %s", setting)
		}
	}
}

func TestLocalGitDirectoryAliases(t *testing.T) {
	testutil.Isolate(t)
	worktree := testutil.Repository(t, false)
	testutil.Commit(t, worktree, "fixture", "source snapshot")
	gitdir := filepath.Join(worktree, ".git")
	// Both accepted Git addresses advertise exactly the same nonempty refs.
	refs := testutil.Git(t, worktree, "ls-remote", worktree)
	if got := testutil.Git(t, worktree, "ls-remote", gitdir); got != refs || refs == "" {
		t.Fatalf("fixture aliases differ: %q versus %q", refs, got)
	}
	base := canonicalTemp(t)
	cases := map[string]string{
		"self":                  strings.NewReplacer("./source.git", worktree, "./backup.git", gitdir).Replace(validYAML),
		"reverse self":          strings.NewReplacer("./source.git", gitdir, "./backup.git", worktree).Replace(validYAML),
		"duplicate source":      strings.ReplaceAll(validYAML, "./source.git", worktree) + "  - name: other\n    source: " + gitdir + "\n    destinations:\n      - name: other\n        url: ./other.git\n",
		"duplicate destination": strings.ReplaceAll(validYAML, "./backup.git", worktree) + "  - name: other\n    source: ./other.git\n    destinations:\n      - name: other\n        url: " + gitdir + "\n",
		"chain":                 strings.ReplaceAll(validYAML, "./backup.git", worktree) + "  - name: other\n    source: " + gitdir + "\n    destinations:\n      - name: other\n        url: ./other.git\n",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode(strings.NewReader(input), base); err == nil {
				t.Fatal("accepted conflicting local Git directory aliases")
			}
		})
	}
	// Keep the configured transport path; identity checks must not rewrite it.
	input := strings.ReplaceAll(validYAML, "./source.git", worktree)
	cfg, err := Decode(strings.NewReader(input), base)
	if err != nil || cfg.Repositories[0].Source != worktree {
		t.Fatalf("independent mapping changed: %+v, %v", cfg, err)
	}
}

func TestLocalWorktreesShareRepositoryOwnership(t *testing.T) {
	testutil.Isolate(t)
	base := canonicalTemp(t)
	worktree := testutil.Repository(t, false)
	testutil.Commit(t, worktree, "fixture", "snapshot")
	linked := filepath.Join(base, "linked")
	testutil.Git(t, worktree, "worktree", "add", "--detach", linked)
	separate := filepath.Join(base, "separate")
	store := filepath.Join(base, "store.git")
	testutil.Git(t, base, "clone", "--no-local", "--separate-git-dir", store, worktree, separate)
	independent := strings.NewReplacer("./source.git", linked, "./backup.git", separate).Replace(validYAML)
	cfg, err := Decode(strings.NewReader(independent), base)
	if err != nil || cfg.Repositories[0].Source != linked || cfg.Repositories[0].Destinations[0].URL != separate {
		t.Fatalf("independent transport paths changed: %+v, %v", cfg, err)
	}
	for _, tc := range []struct{ name, first, second, common string }{
		{"linked", linked, worktree, filepath.Join(worktree, ".git")},
		{"separate", separate, store, store},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := testutil.Git(t, base, "ls-remote", "--refs", tc.first)
			if got := testutil.Git(t, base, "ls-remote", "--refs", tc.second); got != refs || refs == "" {
				t.Fatalf("fixture endpoints differ: %q, %q", refs, got)
			}
			self := strings.NewReplacer("./source.git", tc.first, "./backup.git", tc.second).Replace(validYAML)
			if _, err := Decode(strings.NewReader(self), base); err == nil {
				t.Error("accepted the same repository as source and destination")
			}
			duplicate := strings.ReplaceAll(validYAML, "./backup.git", tc.first) +
				"  - name: other\n    source: ./other.git\n    destinations:\n      - name: backup\n        url: " + tc.second + "\n"
			if _, err := Decode(strings.NewReader(duplicate), base); err == nil {
				t.Error("accepted two owners for the same destination refs")
			}
			overlap := "stateDir: " + filepath.Join(tc.common, "state") + "\n" +
				strings.ReplaceAll(validYAML, "./source.git", tc.first)
			if _, err := Decode(strings.NewReader(overlap), base); err == nil || !strings.Contains(err.Error(), "overlaps stateDir") {
				t.Errorf("cache inside common Git directory: %v", err)
			}
		})
	}
}

func TestDestinationRefMappings(t *testing.T) {
	text := validYAML + "        refMappings:\n          - from: refs/pull/\n            to: refs/upstream/github/pull/\n"
	cfg, err := Decode(strings.NewReader(text), canonicalTemp(t))
	if err != nil {
		t.Fatal(err)
	}
	mappings := cfg.Repositories[0].Destinations[0].RefMappings
	if len(mappings) != 1 || mappings[0].From != "refs/pull/" || mappings[0].To != "refs/upstream/github/pull/" {
		t.Fatal("mapping not decoded")
	}
	if _, err := Decode(strings.NewReader(strings.ReplaceAll(text, "refs/upstream/github/pull/", "refs/pull/")), canonicalTemp(t)); err == nil {
		t.Fatal("ambiguous mapping accepted")
	}
}
