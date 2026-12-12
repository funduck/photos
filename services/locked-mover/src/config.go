package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration that reads from YAML as "15m", "2h", "30s".
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

type Config struct {
	ImmichURL string `yaml:"immich_url"`
	// AdminAPIKey lists and scans libraries, which only an admin can.
	AdminAPIKey string `yaml:"admin_api_key"`
	// APIKeys are one key per account whose photos may be locked. Each locks
	// its own user's assets; the owner of an asset picks the key.
	APIKeys []string `yaml:"api_keys"`
	// DBURL connects to Immich's Postgres as a read-only role: an API key cannot
	// see locked assets, so the DB is how they are found. Startup refuses a
	// role that can write.
	DBURL string `yaml:"db_url"`
	// PollInterval is how often the move loop runs.
	PollInterval Duration `yaml:"poll_interval"`
	// LockInterval is how often the lock loop checks the locked folder. A
	// file there is on the timeline from its import until the next check.
	LockInterval Duration `yaml:"lock_interval"`
	DryRun       bool     `yaml:"dry_run"`
	// LockedDir is the folder, inside each user's top-level folder, that moved
	// files go to: Oleg/pixel/x.jpg becomes Oleg/Locked/pixel/x.jpg.
	LockedDir string `yaml:"locked_dir"`
	Paths     Paths  `yaml:"paths"`
	// TrashDelay is how long a locked photo deleted from the photo viewer
	// stays in the trash before its file is deleted. The Trash page does not
	// show locked photos, so this is the only time it can still be restored.
	TrashDelay Duration `yaml:"trash_delay"`

	State StateConfig `yaml:"state"`
	Jobs  []Job       `yaml:"jobs"`
}

// Paths maps where Immich sees the library to where this container does.
type Paths struct {
	Immich string `yaml:"immich"`
	Local  string `yaml:"local"`
}

type StateConfig struct {
	// Path is one DB for every job; rows are keyed by job name.
	Path         string   `yaml:"path"`
	MaxAttempts  int      `yaml:"max_attempts"`
	RetryBackoff Duration `yaml:"retry_backoff"`
	RetryMax     Duration `yaml:"retry_max"`
}

// Job moves the locked assets of one external library.
type Job struct {
	// Name keys this job's rows in the state DB and tags its log lines.
	Name string `yaml:"name"`
	// Library is an external library name, or its UUID.
	Library string `yaml:"library"`
}

func defaultConfig() Config {
	return Config{
		ImmichURL:    "http://immich-server:2283",
		PollInterval: Duration(15 * time.Minute),
		LockInterval: Duration(time.Minute),
		DryRun:       true,
		LockedDir:    "Locked",
		TrashDelay:   Duration(time.Hour),
		Paths:        Paths{Immich: "/mnt/media/library", Local: "/data"},
		State: StateConfig{
			Path:         "/state/state.db",
			MaxAttempts:  5,
			RetryBackoff: Duration(time.Minute),
			RetryMax:     Duration(6 * time.Hour),
		},
	}
}

// LoadConfig reads path, expands ${VAR} from the environment, and decodes it over
// the defaults. Unknown keys are an error: a typo in a config is worth failing on.
// Empty api_keys are dropped, so an account whose variable is unset is simply
// not served.
func LoadConfig(path string) (Config, error) {
	cfg := defaultConfig()

	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}

	dec := yaml.NewDecoder(strings.NewReader(os.ExpandEnv(string(raw))))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	keys := cfg.APIKeys[:0]
	for _, k := range cfg.APIKeys {
		if k != "" {
			keys = append(keys, k)
		}
	}
	cfg.APIKeys = keys
	return cfg, nil
}

func (c Config) Validate() error {
	var errs []error
	if c.ImmichURL == "" {
		errs = append(errs, errors.New("immich_url is required"))
	}
	if c.AdminAPIKey == "" {
		errs = append(errs, errors.New("admin_api_key is required (is its variable set in .env?)"))
	}
	if len(c.APIKeys) == 0 {
		errs = append(errs, errors.New("api_keys needs at least one key (are their variables set in .env?)"))
	}
	if c.DBURL == "" {
		errs = append(errs, errors.New("db_url is required"))
	}
	if c.PollInterval.D() <= 0 {
		errs = append(errs, errors.New("poll_interval must be positive"))
	}
	if c.LockInterval.D() <= 0 {
		errs = append(errs, errors.New("lock_interval must be positive"))
	}
	if c.TrashDelay.D() < 0 {
		errs = append(errs, errors.New("trash_delay must not be negative"))
	}
	switch {
	case c.LockedDir == "" || c.LockedDir == "." || c.LockedDir == "..":
		errs = append(errs, fmt.Errorf("locked_dir must be a folder name, got %q", c.LockedDir))
	case strings.Contains(c.LockedDir, "/"):
		errs = append(errs, fmt.Errorf("locked_dir must be one folder name, not a path: %q", c.LockedDir))
	case strings.HasPrefix(c.LockedDir, "."):
		// Immich scans external libraries without hidden files, so it would
		// never import the moved file again.
		errs = append(errs, fmt.Errorf("locked_dir %q is hidden, and Immich does not import hidden folders", c.LockedDir))
	}
	for _, p := range []struct{ key, v string }{{"paths.immich", c.Paths.Immich}, {"paths.local", c.Paths.Local}} {
		if !path.IsAbs(p.v) || path.Clean(p.v) != p.v || p.v == "/" {
			errs = append(errs, fmt.Errorf("%s must be a clean absolute path other than /, got %q", p.key, p.v))
		}
	}
	if c.State.Path == "" {
		errs = append(errs, errors.New("state.path is required"))
	}
	if c.State.MaxAttempts < 1 {
		errs = append(errs, errors.New("state.max_attempts must be at least 1"))
	}
	if len(c.Jobs) == 0 {
		errs = append(errs, errors.New("at least one job is required"))
	}

	names := map[string]bool{}
	for i, j := range c.Jobs {
		label := fmt.Sprintf("jobs[%d]", i)
		if j.Name != "" {
			label = fmt.Sprintf("job %q", j.Name)
		}
		switch {
		case j.Name == "":
			errs = append(errs, fmt.Errorf("%s: name is required", label))
		case names[j.Name]:
			errs = append(errs, fmt.Errorf("%s: name is used twice", label))
		}
		names[j.Name] = true
		if j.Library == "" {
			errs = append(errs, fmt.Errorf("%s: library is required", label))
		}
	}
	return errors.Join(errs...)
}
