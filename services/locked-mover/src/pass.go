package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// waitQueues are the Immich queues that turn a moved file into a new asset.
// The asset row exists once they drain; thumbnails and ML can come later.
var waitQueues = []string{"library", "sidecar", "metadataExtraction"}

// AssetDB reads Immich's asset table; *ImmichDB in production.
type AssetDB interface {
	Locked(ctx context.Context, libraryID string) ([]DBAsset, error)
	Trashed(ctx context.Context, libraryID string, before time.Time) ([]DBAsset, error)
	ByID(ctx context.Context, id string) (DBAsset, bool, error)
	ByPath(ctx context.Context, libraryID, path string) (DBAsset, bool, error)
}

// AdminAPI is what the admin key is used for; *Immich in production.
type AdminAPI interface {
	Libraries(ctx context.Context) ([]Library, error)
	ScanLibrary(ctx context.Context, id string) error
	Queues(ctx context.Context) ([]Queue, error)
}

// AccountAPI is what an account's key is used for; *Immich in production.
type AccountAPI interface {
	Me(ctx context.Context) (string, error)
	Lock(ctx context.Context, ids []string) error
}

type Service struct {
	cfg      Config
	db       AssetDB
	admin    AdminAPI
	accounts []AccountAPI
	store    *Store
	log      *slog.Logger
	now      func() time.Time

	// settle is the wait after queuing a scan, before the first queue check;
	// queuePoll the wait between checks; progressEvery how often a long wait
	// is logged.
	settle, queuePoll, progressEvery time.Duration
}

type PassResult struct {
	Planned, Moved, Locked, Skipped, Deleted, Failed int
}

// Pass runs one job: it records new locked assets, deletes the files of
// trashed ones, then takes every due row one step further. Moves come first,
// then one library scan for all of them, then the locks.
func (s *Service) Pass(ctx context.Context, job Job) (PassResult, error) {
	var res PassResult
	log := s.log.With("job", job.Name)

	lib, err := s.library(ctx, job.Library)
	if err != nil {
		return res, err
	}
	if ok, err := mounted(s.cfg.Paths.Local); err != nil {
		return res, err
	} else if !ok {
		return res, fmt.Errorf("%s is empty (is the volume mounted?): skipping the pass", s.cfg.Paths.Local)
	}
	owners, err := s.owners(ctx)
	if err != nil {
		return res, err
	}

	if err := s.discover(ctx, log, job, lib, owners, &res); err != nil {
		return res, err
	}
	if err := s.purgeTrashed(ctx, log, job, lib, &res); err != nil {
		return res, err
	}
	if s.cfg.DryRun {
		return res, nil
	}
	if err := s.moveDue(ctx, log, job, &res); err != nil {
		return res, err
	}
	if err := s.importDue(ctx, log, job, lib, &res); err != nil {
		return res, err
	}
	return res, s.lockDue(ctx, log, job, owners, &res)
}

// library resolves a library name or UUID.
func (s *Service) library(ctx context.Context, nameOrID string) (Library, error) {
	libs, err := s.admin.Libraries(ctx)
	if err != nil {
		return Library{}, fmt.Errorf("list libraries: %w", err)
	}
	var matches []Library
	for _, l := range libs {
		if l.ID == nameOrID {
			return l, nil
		}
		if l.Name == nameOrID {
			matches = append(matches, l)
		}
	}
	switch len(matches) {
	case 0:
		return Library{}, fmt.Errorf("no external library named %q", nameOrID)
	case 1:
		return matches[0], nil
	default:
		return Library{}, fmt.Errorf("%d libraries are named %q: use the library ID instead", len(matches), nameOrID)
	}
}

// owners maps each configured key's user ID to its client.
func (s *Service) owners(ctx context.Context) (map[string]AccountAPI, error) {
	out := map[string]AccountAPI{}
	for i, a := range s.accounts {
		id, err := a.Me(ctx)
		if err != nil {
			return nil, fmt.Errorf("api_keys[%d]: %w", i, err)
		}
		out[id] = a
	}
	return out, nil
}

// discover records a row for each locked asset seen for the first time,
// either with its target path or as skipped. In a dry run it only logs.
// Assets whose owner has no key are left unrecorded, so they are picked up
// once a key is added: moving one would leave the new asset unlocked.
func (s *Service) discover(ctx context.Context, log *slog.Logger, job Job, lib Library, owners map[string]AccountAPI, res *PassResult) error {
	assets, err := s.db.Locked(ctx, lib.ID)
	if err != nil {
		return fmt.Errorf("list locked assets: %w", err)
	}
	for _, a := range assets {
		rel, inside := relPath(s.cfg.Paths.Immich, a.Path)
		if inside && inLocked(rel, s.cfg.LockedDir) {
			continue
		}
		if _, found, err := s.store.Lookup(ctx, job.Name, a.ID); err != nil {
			return err
		} else if found {
			continue
		}

		m := Move{Job: job.Name, AssetID: a.ID, OwnerID: a.OwnerID, OldPath: a.Path, Step: StepDiscovered}
		target, inUser := lockedRel(rel, s.cfg.LockedDir)
		switch {
		case !inside:
			m.Step, m.Note = StepSkipped, "outside paths.immich "+s.cfg.Paths.Immich
		case !inUser:
			m.Step, m.Note = StepSkipped, "not inside a user's folder"
		case a.MotionPath != "" && isInside(s.cfg.Paths.Immich, a.MotionPath):
			m.Step, m.Note = StepSkipped, "live photo with a separate video file, which would be left behind: "+a.MotionPath
		case owners[a.OwnerID] == nil:
			log.Warn("no API key for the owner of a locked asset: not moving it",
				"asset", a.ID, "owner", a.OwnerID, "file", a.Path)
			res.Failed++
			continue
		default:
			local, err := freeTarget(s.local(target), a.ID)
			if err != nil {
				log.Error("no free target", "asset", a.ID, "file", a.Path, "err", err)
				res.Failed++
				continue
			}
			newRel, _ := relPath(s.cfg.Paths.Local, filepath.ToSlash(local))
			m.NewPath = path.Join(s.cfg.Paths.Immich, newRel)
		}

		if s.cfg.DryRun {
			if m.Step == StepSkipped {
				log.Info("would skip", "asset", a.ID, "file", a.Path, "reason", m.Note)
			} else {
				log.Info("would move", "asset", a.ID, "from", a.Path, "to", m.NewPath)
			}
			res.Planned++
			continue
		}
		if err := s.store.Insert(ctx, m); err != nil {
			return fmt.Errorf("record %s: %w", a.ID, err)
		}
		if m.Step == StepSkipped {
			log.Info("skipped", "asset", a.ID, "file", a.Path, "reason", m.Note)
			res.Skipped++
		}
	}
	return nil
}

// purgeTrashed deletes the files of locked assets that have been in the trash
// for trash_delay. The photo viewer trashes a locked photo instead of deleting
// it, and the Trash page does not show locked photos, so it would sit there
// unseen until the trash is emptied. No API key can delete a locked asset, so
// the file is deleted here; Immich's library watcher then drops the row, or
// the next scan takes it offline. Only files in a user's locked folder are
// deleted: anything else is recorded and left alone. In a dry run it only logs.
func (s *Service) purgeTrashed(ctx context.Context, log *slog.Logger, job Job, lib Library, res *PassResult) error {
	assets, err := s.db.Trashed(ctx, lib.ID, s.now().Add(-s.cfg.TrashDelay.D()))
	if err != nil {
		return fmt.Errorf("list trashed locked assets: %w", err)
	}
	for _, a := range assets {
		if done, err := s.store.Purged(ctx, job.Name, a.ID); err != nil {
			return err
		} else if done {
			continue
		}

		p := Purge{Job: job.Name, AssetID: a.ID, Path: a.Path, Outcome: PurgeDeleted}
		rel, inside := relPath(s.cfg.Paths.Immich, a.Path)
		if !inside || !inLocked(rel, s.cfg.LockedDir) {
			p.Outcome, p.Note = PurgeLeft, "trashed locked photo outside a "+s.cfg.LockedDir+
				"/ folder: empty the trash, or delete the file by hand"
		}

		if s.cfg.DryRun {
			if p.Outcome == PurgeLeft {
				log.Info("would leave trashed", "asset", a.ID, "file", a.Path, "reason", p.Note)
			} else {
				log.Info("would delete trashed", "asset", a.ID, "file", a.Path, "trashed_at", a.TrashedAt)
			}
			res.Planned++
			continue
		}
		if p.Outcome == PurgeLeft {
			if err := s.store.RecordPurge(ctx, p); err != nil {
				return err
			}
			log.Warn(p.Note, "asset", a.ID, "file", a.Path)
			continue
		}

		files, err := s.purgeFiles(ctx, a)
		if err != nil {
			log.Error("delete trashed", "asset", a.ID, "file", a.Path, "err", err)
			res.Failed++
			continue
		}
		if files == nil {
			continue // restored since it was listed
		}
		if err := s.store.RecordPurge(ctx, p); err != nil {
			return err
		}
		log.Info("deleted trashed", "asset", a.ID, "files", strings.Join(files, ", "))
		res.Deleted++
	}
	return nil
}

// purgeFiles deletes a trashed asset's file, its sidecars and, if it sits in
// the locked folder too, a live photo's video file, as Immich's own delete
// does. It checks first that the asset is still in the trash, and returns nil
// if not. A file that is already gone is not an error.
func (s *Service) purgeFiles(ctx context.Context, a DBAsset) ([]string, error) {
	cur, found, err := s.db.ByID(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	if !found || cur.Status != "trashed" || cur.Visibility != "locked" {
		return nil, nil
	}

	paths := []string{a.Path}
	if rel, ok := relPath(s.cfg.Paths.Immich, a.MotionPath); ok && inLocked(rel, s.cfg.LockedDir) {
		paths = append(paths, a.MotionPath)
	}
	deleted := []string{}
	for _, p := range paths {
		local := s.immichLocal(p)
		for _, f := range append([]string{local}, sidecars(local)...) {
			gone, err := removeFile(f)
			if err != nil {
				return nil, err
			}
			if gone {
				deleted = append(deleted, f)
			}
		}
	}
	return deleted, nil
}

// moveDue moves the files of due discovered rows. A row whose file is already
// at the target was moved before a crash.
func (s *Service) moveDue(ctx context.Context, log *slog.Logger, job Job, res *PassResult) error {
	rows, err := s.store.Due(ctx, job.Name, StepDiscovered, s.now())
	if err != nil {
		return err
	}
	for _, m := range rows {
		note, err := s.move(ctx, m)
		switch {
		case err != nil:
			if err := s.fail(ctx, log, m, err, res); err != nil {
				return err
			}
		case note != "":
			if err := s.store.Advance(ctx, job.Name, m.AssetID, StepSkipped, "", note); err != nil {
				return err
			}
			log.Info("skipped", "asset", m.AssetID, "file", m.OldPath, "reason", note)
			res.Skipped++
		default:
			if err := s.store.Advance(ctx, job.Name, m.AssetID, StepMoved, "", ""); err != nil {
				return err
			}
			log.Info("moved", "asset", m.AssetID, "from", m.OldPath, "to", m.NewPath)
			res.Moved++
		}
	}
	return nil
}

// move moves one file, or returns a note if it should not be moved after all.
func (s *Service) move(ctx context.Context, m Move) (string, error) {
	src, dst := s.immichLocal(m.OldPath), s.immichLocal(m.NewPath)
	srcOK, err := exists(src)
	if err != nil {
		return "", err
	}
	dstOK, err := exists(dst)
	if err != nil {
		return "", err
	}
	switch {
	case !srcOK && dstOK:
		return "", nil
	case srcOK && dstOK:
		return "", fmt.Errorf("both %s and %s exist", src, dst)
	case !srcOK:
		return "", fmt.Errorf("%s is missing", src)
	}

	// It may have been unlocked or deleted since it was discovered.
	a, found, err := s.db.ByID(ctx, m.AssetID)
	if err != nil {
		return "", err
	}
	if !found || a.Deleted || a.Visibility != "locked" {
		return "no longer locked when its turn came", nil
	}
	return "", moveFile(src, dst)
}

// importDue scans the library once for all moved rows, waits for Immich, and
// saves each new asset's ID. The ID is saved before locking because no API
// key can look the asset up afterwards.
func (s *Service) importDue(ctx context.Context, log *slog.Logger, job Job, lib Library, res *PassResult) error {
	rows, err := s.store.Due(ctx, job.Name, StepMoved, s.now())
	if err != nil || len(rows) == 0 {
		return err
	}
	if err := s.admin.ScanLibrary(ctx, lib.ID); err != nil {
		return fmt.Errorf("scan library: %w", err)
	}
	if err := s.waitIdle(ctx, log); err != nil {
		return err
	}

	for _, m := range rows {
		a, found, err := s.db.ByPath(ctx, lib.ID, m.NewPath)
		if err != nil {
			return err
		}
		if !found {
			if err := s.fail(ctx, log, m, fmt.Errorf("Immich has not imported %s yet", m.NewPath), res); err != nil {
				return err
			}
			continue
		}
		note, err := s.oldAssetNote(ctx, m)
		if err != nil {
			return err
		}
		step := StepImported
		if a.Visibility == "locked" {
			step = StepDone // locked by hand before this pass got to it
		}
		if err := s.store.Advance(ctx, job.Name, m.AssetID, step, a.ID, note); err != nil {
			return err
		}
		log.Info("imported", "asset", m.AssetID, "new_asset", a.ID, "file", m.NewPath)
		if note != "" {
			log.Warn(note, "asset", m.AssetID)
		}
	}
	return nil
}

// oldAssetNote checks that the scan took the old asset offline. Immich then
// trashes it, and emptying the trash removes it. An API key cannot delete it
// sooner: it is locked, and only a PIN-elevated session can touch it.
func (s *Service) oldAssetNote(ctx context.Context, m Move) (string, error) {
	a, found, err := s.db.ByID(ctx, m.AssetID)
	if err != nil || !found || a.IsOffline {
		return "", err
	}
	return "old asset is still online after the scan: remove it from the Locked folder by hand", nil
}

// lockDue locks the new assets of due imported rows.
func (s *Service) lockDue(ctx context.Context, log *slog.Logger, job Job, owners map[string]AccountAPI, res *PassResult) error {
	rows, err := s.store.Due(ctx, job.Name, StepImported, s.now())
	if err != nil {
		return err
	}
	for _, m := range rows {
		if err := s.lock(ctx, m, owners); err != nil {
			if err := s.fail(ctx, log, m, err, res); err != nil {
				return err
			}
			continue
		}
		if err := s.store.Advance(ctx, job.Name, m.AssetID, StepDone, "", ""); err != nil {
			return err
		}
		log.Info("locked", "asset", m.AssetID, "new_asset", m.NewID, "file", m.NewPath)
		res.Locked++
	}
	return nil
}

func (s *Service) lock(ctx context.Context, m Move, owners map[string]AccountAPI) error {
	a, found, err := s.db.ByID(ctx, m.NewID)
	switch {
	case err != nil:
		return err
	case !found || a.Deleted:
		return fmt.Errorf("new asset %s is gone", m.NewID)
	case a.Visibility == "locked":
		return nil
	}
	acct := owners[m.OwnerID]
	if acct == nil {
		return fmt.Errorf("no API key for owner %s", m.OwnerID)
	}
	return acct.Lock(ctx, []string{m.NewID})
}

func (s *Service) fail(ctx context.Context, log *slog.Logger, m Move, cause error, res *PassResult) error {
	status, err := s.store.MarkFailed(ctx, m.Job, m.AssetID, cause, s.cfg.State)
	if err != nil {
		return err
	}
	log.Warn("step failed", "asset", m.AssetID, "step", m.Step, "status", status, "err", cause)
	res.Failed++
	return nil
}

// local maps a library-relative slash path to this container's path.
func (s *Service) local(rel string) string {
	return filepath.Join(s.cfg.Paths.Local, filepath.FromSlash(rel))
}

// immichLocal maps a path as Immich sees it to this container's path. Rows
// only hold paths that relPath accepted.
func (s *Service) immichLocal(p string) string {
	rel, _ := relPath(s.cfg.Paths.Immich, p)
	return s.local(rel)
}

// waitIdle waits until the queues a scan feeds have been empty for two checks
// in a row: a job finishing in one queue can enqueue the next one's.
func (s *Service) waitIdle(ctx context.Context, log *slog.Logger) error {
	start := s.now()
	deadline := start.Add(s.cfg.QueueTimeout.D())
	wait := s.settle
	idle := 0
	var lastNames string
	var lastLog time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = s.queuePoll

		queues, err := s.admin.Queues(ctx)
		if err != nil {
			return fmt.Errorf("read queues: %w", err)
		}
		var busy, names, paused []string
		for _, q := range queues {
			if !slices.Contains(waitQueues, q.Name) || q.Pending() == 0 {
				continue
			}
			busy = append(busy, fmt.Sprintf("%s: %d pending", q.Name, q.Pending()))
			names = append(names, q.Name)
			if q.IsPaused {
				paused = append(paused, q.Name)
			}
		}
		if len(busy) == 0 {
			if idle++; idle == 2 {
				return nil
			}
			continue
		}
		idle = 0
		if n := strings.Join(names, ","); n != lastNames || s.now().Sub(lastLog) >= s.progressEvery {
			log.Info("waiting for Immich", "busy", strings.Join(busy, "; "),
				"waited", s.now().Sub(start).Round(time.Second))
			if len(paused) > 0 && n != lastNames {
				log.Warn("Immich queues are paused and will not drain until resumed (Administration -> Job Queues)",
					"paused", strings.Join(paused, ","))
			}
			lastNames, lastLog = n, s.now()
		}
		if s.now().After(deadline) {
			return errors.New("Immich still busy after " + s.cfg.QueueTimeout.D().String() + "; trying again next pass")
		}
	}
}
