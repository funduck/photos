package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExampleConfigLoads(t *testing.T) {
	t.Setenv("LOCKED_MOVER_ADMIN_API_KEY", "admin")
	t.Setenv("LOCKED_MOVER_API_KEY_OLEG", "oleg")
	t.Setenv("LOCKED_MOVER_API_KEY_KATE", "")
	t.Setenv("LOCKED_MOVER_DB_PASSWORD", "pw")

	cfg, err := LoadConfig("../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if !cfg.DryRun {
		t.Error("example config must start in dry run")
	}
	// An unset account's key is dropped, not kept as "".
	if len(cfg.APIKeys) != 1 || cfg.APIKeys[0] != "oleg" {
		t.Errorf("api_keys = %q, want [oleg]", cfg.APIKeys)
	}
}

func TestUnknownKeyFails(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("dryrun: false\n"), 0o644)
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestValidateLockedDir(t *testing.T) {
	for _, dir := range []string{"", ".locked-album", "a/b", ".."} {
		cfg := validConfig()
		cfg.LockedDir = dir
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "locked_dir") {
			t.Errorf("locked_dir %q: err = %v, want a locked_dir error", dir, err)
		}
	}
}

func TestValidatePaths(t *testing.T) {
	cfg := validConfig()
	cfg.Paths.Immich = "/mnt/media/library/"
	cfg.Paths.Local = "data"
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "paths.immich") || !strings.Contains(err.Error(), "paths.local") {
		t.Fatalf("err = %v, want both paths rejected", err)
	}
}

func TestValidateTrashDelay(t *testing.T) {
	cfg := validConfig()
	cfg.TrashDelay = Duration(-time.Minute)
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "trash_delay") {
		t.Fatalf("err = %v, want a trash_delay error", err)
	}
	cfg.TrashDelay = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("trash_delay 0: %v", err)
	}
}

func TestValidateLockInterval(t *testing.T) {
	cfg := validConfig()
	cfg.LockInterval = 0
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "lock_interval") {
		t.Fatalf("err = %v, want a lock_interval error", err)
	}
}

func validConfig() Config {
	cfg := defaultConfig()
	cfg.AdminAPIKey = "admin"
	cfg.APIKeys = []string{"oleg"}
	cfg.DBURL = "postgres://x"
	cfg.Jobs = []Job{{Name: "oleg", Library: "Oleg"}}
	return cfg
}
