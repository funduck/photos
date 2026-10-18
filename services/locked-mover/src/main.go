// Command locked-mover moves the files of assets locked in Immich into each
// user's locked folder, and locks the assets Immich imports from there. See
// ../README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "locked-mover:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath = flag.String("config", "/config/config.yaml", "path to the config file")
		once       = flag.Bool("once", false, "run a single pass and exit, instead of polling")
		report     = flag.Bool("report", false, "print per-job totals, failures and notes, then exit")
		logLevel   = flag.String("log-level", "info", "debug, info, warn or error")
		dryRun     = flag.String("dry-run", "", "override the config's dry_run (true or false)")
	)
	flag.Parse()
	log := newLogger(*logLevel)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		return err
	}
	if *dryRun != "" {
		v, err := parseBool(*dryRun)
		if err != nil {
			return fmt.Errorf("-dry-run: %w", err)
		}
		cfg.DryRun = v
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	store, err := OpenStore(cfg.State.Path)
	if err != nil {
		return fmt.Errorf("open state %s: %w", cfg.State.Path, err)
	}
	defer store.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Once the first signal has been seen, restore default handling so a second
	// one kills the process outright.
	go func() {
		<-ctx.Done()
		stop()
	}()

	if *report {
		return printReport(ctx, store, cfg)
	}

	db, err := OpenImmichDB(ctx, cfg.DBURL)
	if err != nil {
		return fmt.Errorf("immich db: %w", err)
	}
	defer db.Close()

	s := &Service{
		cfg:           cfg,
		db:            db,
		admin:         NewImmich(cfg.ImmichURL, cfg.AdminAPIKey, nil),
		store:         store,
		log:           log,
		now:           time.Now,
		settle:        5 * time.Second,
		queuePoll:     5 * time.Second,
		progressEvery: time.Minute,
	}
	for _, k := range cfg.APIKeys {
		s.accounts = append(s.accounts, NewImmich(cfg.ImmichURL, k, nil))
	}
	for _, j := range cfg.Jobs {
		log.Info("job", "job", j.Name, "library", j.Library, "locked_dir", cfg.LockedDir, "dry_run", cfg.DryRun)
	}

	for {
		passAll(ctx, s)
		if *once {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(cfg.PollInterval.D()):
		}
	}
}

// passAll runs one pass per job. A failing job is logged and retried next
// poll; it does not hold up the others.
func passAll(ctx context.Context, s *Service) {
	for _, j := range s.cfg.Jobs {
		res, err := s.Pass(ctx, j)
		if errors.Is(err, context.Canceled) {
			return
		}
		if err != nil {
			s.log.Error("pass failed", "job", j.Name, "err", err)
			continue
		}
		if res != (PassResult{}) {
			s.log.Info("pass done", "job", j.Name, "would_do", res.Planned, "moved", res.Moved,
				"locked", res.Locked, "skipped", res.Skipped, "deleted", res.Deleted, "failed", res.Failed)
		}
	}
}

func printReport(ctx context.Context, store *Store, cfg Config) error {
	for _, j := range cfg.Jobs {
		counts, err := store.Counts(ctx, j.Name)
		if err != nil {
			return err
		}
		fmt.Printf("%s (library %q)\n", j.Name, j.Library)
		fmt.Printf("  done %d, in progress %d, skipped %d\n", counts[StepDone],
			counts[StepDiscovered]+counts[StepMoved]+counts[StepImported], counts[StepSkipped])

		failures, err := store.Failures(ctx, j.Name)
		if err != nil {
			return err
		}
		for _, f := range failures {
			when := "parked"
			if f.Status == StatusFailed {
				when = "retry at " + time.Unix(f.NextRetry, 0).Format(time.DateTime)
			}
			fmt.Printf("  %s  %s, %d attempts, %s: %s\n", f.OldPath, f.Step, f.Attempts, when, firstLine(f.LastError))
		}

		notes, err := store.Notes(ctx, j.Name)
		if err != nil {
			return err
		}
		for _, n := range notes {
			fmt.Printf("  %s  %s: %s\n", n.OldPath, n.Step, n.Note)
		}

		deleted, err := store.Purges(ctx, j.Name, PurgeDeleted)
		if err != nil {
			return err
		}
		left, err := store.Purges(ctx, j.Name, PurgeLeft)
		if err != nil {
			return err
		}
		fmt.Printf("  trashed locked photos: deleted %d, left %d\n", len(deleted), len(left))
		for _, p := range left {
			fmt.Printf("  %s  left: %s\n", p.Path, p.Note)
		}
	}
	return nil
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

func parseBool(s string) (bool, error) {
	switch s {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	}
	return false, fmt.Errorf("expected true or false, got %q", s)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
