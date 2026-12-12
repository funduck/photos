// Command locked-mover keeps each user's locked folder and Immich's Locked
// folder the same. Two independent loops: the move loop moves the files of
// assets locked in Immich into the locked folder, and the lock loop locks
// every asset whose file is there. See ../README.md.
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
	"sync"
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

	db, err := WaitImmichDB(ctx, cfg.DBURL, log, 10*time.Minute)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("immich db: %w", err)
	}
	defer db.Close()

	s := &Service{
		cfg:   cfg,
		db:    db,
		admin: NewImmich(cfg.ImmichURL, cfg.AdminAPIKey, nil),
		store: store,
		log:   log,
		now:   time.Now,
	}
	for _, k := range cfg.APIKeys {
		s.accounts = append(s.accounts, NewImmich(cfg.ImmichURL, k, nil))
	}
	locker := NewLocker(s)
	for _, j := range cfg.Jobs {
		log.Info("job", "job", j.Name, "library", j.Library, "locked_dir", cfg.LockedDir, "dry_run", cfg.DryRun)
	}

	if *once {
		passAll(ctx, s)
		lockAll(ctx, locker, log)
		return nil
	}

	// The loops are independent: a slow move pass does not hold up the locks.
	var wg sync.WaitGroup
	wg.Go(func() { every(ctx, cfg.PollInterval.D(), func() { passAll(ctx, s) }) })
	wg.Go(func() { every(ctx, cfg.LockInterval.D(), func() { lockAll(ctx, locker, log) }) })
	wg.Wait()
	return nil
}

// every runs f now and then every d after it returns, until ctx is done.
func every(ctx context.Context, d time.Duration, f func()) {
	for {
		f()
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

// passAll runs one pass per job. A failing job is logged and retried next
// poll; it does not hold up the others.
func passAll(ctx context.Context, s *Service) {
	if s.outage == nil {
		s.outage = outage{}
	}
	for _, j := range s.cfg.Jobs {
		res, err := s.Pass(ctx, j)
		if errors.Is(err, context.Canceled) {
			return
		}
		if err != nil {
			s.log.Error("pass failed", "job", j.Name, "err", err)
			s.outage.failed(j.Name, s.now())
			continue
		}
		if since, ok := s.outage.recovered(j.Name); ok {
			s.log.Info("pass works again", "job", j.Name, "failing_since", since.Format(time.DateTime))
		}
		if res != (PassResult{}) {
			s.log.Info("pass done", "job", j.Name, "would_do", res.Planned, "moved", res.Moved,
				"skipped", res.Skipped, "deleted", res.Deleted, "failed", res.Failed)
		}
	}
}

// outage holds, per job, when its passes started failing. A pass with nothing
// to do logs nothing, so without a line when they work again the log would
// end on the last error, as if the service were still down.
type outage map[string]time.Time

func (o outage) failed(job string, now time.Time) {
	if _, ok := o[job]; !ok {
		o[job] = now
	}
}

// recovered forgets a job's outage, and returns when it started, if it had one.
func (o outage) recovered(job string) (time.Time, bool) {
	since, ok := o[job]
	delete(o, job)
	return since, ok
}

func printReport(ctx context.Context, store *Store, cfg Config) error {
	for _, j := range cfg.Jobs {
		counts, err := store.Counts(ctx, j.Name)
		if err != nil {
			return err
		}
		fmt.Printf("%s (library %q)\n", j.Name, j.Library)
		fmt.Printf("  moved %d, in progress %d, skipped %d\n", counts[StepDone],
			counts[StepDiscovered], counts[StepSkipped])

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
