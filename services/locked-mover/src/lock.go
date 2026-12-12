package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Locker is the lock loop: every asset whose file is in a user's locked folder
// is locked in Immich. The folder is the source of truth, so an asset unlocked
// in Immich is locked again; to unlock a photo, move its file out of the
// folder. This covers files the move loop put there and files dropped there by
// hand alike, and it keeps no state.
type Locker struct {
	s *Service

	// The library and the key owners are resolved once per poll_interval, not
	// on every check.
	cache map[string]lockerCache
	// reported holds the assets already logged as would-lock (dry run) or as
	// having no key, so a check every minute does not repeat them.
	reported map[string]bool
	outage   outage
}

type lockerCache struct {
	lib    Library
	owners map[string]AccountAPI
	at     time.Time
}

type LockResult struct {
	Planned, Locked, Failed int
}

func NewLocker(s *Service) *Locker {
	return &Locker{s: s, cache: map[string]lockerCache{}, reported: map[string]bool{}, outage: outage{}}
}

// Pass locks one job's assets in the locked folder, one request per owner.
func (l *Locker) Pass(ctx context.Context, job Job) (LockResult, error) {
	var res LockResult
	s := l.s
	log := s.log.With("job", job.Name)

	c, err := l.resolve(ctx, job)
	if err != nil {
		return res, err
	}
	assets, err := s.db.InLocked(ctx, c.lib.ID, s.cfg.Paths.Immich, s.cfg.LockedDir)
	if err != nil {
		return res, fmt.Errorf("list assets in the locked folder: %w", err)
	}

	byOwner := map[string][]DBAsset{}
	for _, a := range assets {
		if rel, ok := relPath(s.cfg.Paths.Immich, a.Path); !ok || !inLocked(rel, s.cfg.LockedDir) {
			continue
		}
		if c.owners[a.OwnerID] == nil {
			if !l.reported[a.ID] {
				log.Warn("no API key for the owner of an asset in the locked folder: not locking it",
					"asset", a.ID, "owner", a.OwnerID, "file", a.Path)
				l.reported[a.ID] = true
			}
			res.Failed++
			continue
		}
		if s.cfg.DryRun {
			if !l.reported[a.ID] {
				log.Info("would lock", "asset", a.ID, "file", a.Path, "visibility", a.Visibility)
				l.reported[a.ID] = true
			}
			res.Planned++
			continue
		}
		byOwner[a.OwnerID] = append(byOwner[a.OwnerID], a)
	}

	for owner, as := range byOwner {
		ids := make([]string, len(as))
		for i, a := range as {
			ids[i] = a.ID
		}
		if err := c.owners[owner].Lock(ctx, ids); err != nil {
			log.Error("lock", "owner", owner, "assets", len(ids), "err", err)
			res.Failed += len(ids)
			continue
		}
		for _, a := range as {
			log.Info("locked", "asset", a.ID, "file", a.Path)
		}
		res.Locked += len(ids)
	}
	return res, nil
}

// resolve returns the job's library and key owners, from the cache while it
// is younger than poll_interval.
func (l *Locker) resolve(ctx context.Context, job Job) (lockerCache, error) {
	s := l.s
	if c, ok := l.cache[job.Name]; ok && s.now().Sub(c.at) < s.cfg.PollInterval.D() {
		return c, nil
	}
	lib, err := s.library(ctx, job.Library)
	if err != nil {
		return lockerCache{}, err
	}
	owners, err := s.owners(ctx)
	if err != nil {
		return lockerCache{}, err
	}
	c := lockerCache{lib: lib, owners: owners, at: s.now()}
	l.cache[job.Name] = c
	return c, nil
}

// lockAll runs one lock pass per job. A failing job is logged and retried
// next check.
func lockAll(ctx context.Context, l *Locker, log *slog.Logger) {
	for _, j := range l.s.cfg.Jobs {
		res, err := l.Pass(ctx, j)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Error("lock pass failed", "job", j.Name, "err", err)
			l.outage.failed(j.Name, l.s.now())
			continue
		}
		if since, ok := l.outage.recovered(j.Name); ok {
			log.Info("lock pass works again", "job", j.Name, "failing_since", since.Format(time.DateTime))
		}
		if res.Locked > 0 {
			log.Info("lock pass done", "job", j.Name, "locked", res.Locked, "failed", res.Failed)
		}
	}
}
