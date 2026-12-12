package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Steps of a move. A row is created at StepDiscovered with its target path
// already chosen, so a move cut short by a crash resumes with the same target.
// Locking what Immich imports from the target is the lock loop's job, which
// needs no state.
const (
	StepDiscovered = "discovered" // target chosen, file not moved yet
	StepDone       = "done"       // file at the target
	StepSkipped    = "skipped"    // never moved; Note says why
)

// Status values: whether a row's current step is due, waiting out a backoff,
// or parked after max_attempts.
const (
	StatusOK              = "ok"
	StatusFailed          = "failed"
	StatusFailedPermanent = "failed_permanent"
)

// Outcomes of a trashed locked asset, in the purged table.
const (
	PurgeDeleted = "deleted" // its files were deleted
	PurgeLeft    = "left"    // outside a locked folder, so left alone; Note says why
)

const schemaVersion = 3

// Move is one row of the moves table: one locked asset whose file is moved.
type Move struct {
	Job     string
	AssetID string // the old asset, the one locked by hand
	OwnerID string
	Step    string
	Status  string
	OldPath string // as Immich sees it
	NewPath string // as Immich sees it
	NewID   string // set by older versions, which also locked the new asset
	// Note is the reason for a skip, or a warning on a finished move.
	Note      string
	Attempts  int
	LastError string
	NextRetry int64
	UpdatedAt int64
}

// Store remembers each locked asset it has seen. It, and not Immich, is the
// answer to "was this moved already", and it holds the new asset's ID, which
// no API key can look up once that asset is locked.
type Store struct {
	db *sql.DB
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}

	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS moves (
			job        TEXT    NOT NULL,
			asset_id   TEXT    NOT NULL,
			owner_id   TEXT    NOT NULL,
			step       TEXT    NOT NULL,
			status     TEXT    NOT NULL,
			old_path   TEXT    NOT NULL,
			new_path   TEXT    NOT NULL DEFAULT '',
			new_id     TEXT    NOT NULL DEFAULT '',
			note       TEXT    NOT NULL DEFAULT '',
			attempts   INTEGER NOT NULL DEFAULT 0,
			last_error TEXT    NOT NULL DEFAULT '',
			first_seen INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			next_retry INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (job, asset_id)
		) WITHOUT ROWID;
		CREATE INDEX IF NOT EXISTS moves_step_idx ON moves(job, step);`,
		`CREATE TABLE IF NOT EXISTS purged (
			job      TEXT    NOT NULL,
			asset_id TEXT    NOT NULL,
			path     TEXT    NOT NULL,
			outcome  TEXT    NOT NULL,
			note     TEXT    NOT NULL DEFAULT '',
			at       INTEGER NOT NULL,
			PRIMARY KEY (job, asset_id)
		) WITHOUT ROWID;`,
		// The import and lock steps moved to the lock loop: a row past the
		// move is done, and the lock loop locks whatever it left behind.
		`UPDATE moves SET step = 'done', status = 'ok', attempts = 0, last_error = '', next_retry = 0
		  WHERE step IN ('moved', 'imported');`,
	}
	for i := v; i < len(migrations); i++ {
		if _, err := s.db.Exec(migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	if v < schemaVersion {
		if _, err := s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
			return err
		}
	}
	return nil
}

const moveColumns = `job, asset_id, owner_id, step, status, old_path, new_path, new_id, note,
	attempts, last_error, next_retry, updated_at`

func scanMove(r interface{ Scan(...any) error }) (Move, error) {
	var m Move
	err := r.Scan(&m.Job, &m.AssetID, &m.OwnerID, &m.Step, &m.Status, &m.OldPath, &m.NewPath, &m.NewID,
		&m.Note, &m.Attempts, &m.LastError, &m.NextRetry, &m.UpdatedAt)
	return m, err
}

// Lookup returns the row for (job, assetID), if any.
func (s *Store) Lookup(ctx context.Context, job, assetID string) (Move, bool, error) {
	m, err := scanMove(s.db.QueryRowContext(ctx,
		`SELECT `+moveColumns+` FROM moves WHERE job = ? AND asset_id = ?`, job, assetID))
	if errors.Is(err, sql.ErrNoRows) {
		return Move{}, false, nil
	}
	return m, err == nil, err
}

// Insert creates a row. It fails if the asset already has one.
func (s *Store) Insert(ctx context.Context, m Move) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO moves (job, asset_id, owner_id, step, status, old_path, new_path, note, first_seen, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.Job, m.AssetID, m.OwnerID, m.Step, StatusOK, m.OldPath, m.NewPath, m.Note, now, now)
	return err
}

// Advance moves a row on to step, saving note if it is set, and clears its
// failures: each step gets its own max_attempts.
func (s *Store) Advance(ctx context.Context, job, assetID, step, note string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE moves SET
		   step       = ?,
		   status     = ?,
		   note       = CASE WHEN ? = '' THEN note ELSE ? END,
		   attempts   = 0,
		   last_error = '',
		   next_retry = 0,
		   updated_at = ?
		 WHERE job = ? AND asset_id = ?`,
		step, StatusOK, note, note, time.Now().Unix(), job, assetID)
	return err
}

// MarkFailed records a failed attempt at a row's current step and returns the
// status it settled on, so the caller can tell a retryable failure from a
// parked one.
func (s *Store) MarkFailed(ctx context.Context, job, assetID string, cause error, c StateConfig) (string, error) {
	var attempts int
	err := s.db.QueryRowContext(ctx,
		`SELECT attempts FROM moves WHERE job = ? AND asset_id = ?`, job, assetID).Scan(&attempts)
	if err != nil {
		return "", err
	}
	attempts++

	status := StatusFailed
	var nextRetry int64
	if attempts >= c.MaxAttempts {
		status = StatusFailedPermanent
	} else {
		nextRetry = time.Now().Add(backoff(c, attempts)).Unix()
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE moves SET status = ?, attempts = ?, last_error = ?, next_retry = ?, updated_at = ?
		 WHERE job = ? AND asset_id = ?`,
		status, attempts, cause.Error(), nextRetry, time.Now().Unix(), job, assetID)
	return status, err
}

// backoff grows exponentially from RetryBackoff, capped at RetryMax.
func backoff(c StateConfig, attempts int) time.Duration {
	d := c.RetryBackoff.D()
	for i := 1; i < attempts && d < c.RetryMax.D(); i++ {
		d *= 2
	}
	return min(d, c.RetryMax.D())
}

// Due lists a job's unfinished rows at step that are not parked and not
// waiting out a backoff at now.
func (s *Store) Due(ctx context.Context, job, step string, now time.Time) ([]Move, error) {
	return s.list(ctx,
		`SELECT `+moveColumns+` FROM moves
		  WHERE job = ? AND step = ? AND (status = ? OR (status = ? AND next_retry <= ?))
		  ORDER BY old_path`,
		job, step, StatusOK, StatusFailed, now.Unix())
}

// Failures lists a job's parked or retrying rows, newest first.
func (s *Store) Failures(ctx context.Context, job string) ([]Move, error) {
	return s.list(ctx,
		`SELECT `+moveColumns+` FROM moves WHERE job = ? AND status IN (?, ?) ORDER BY updated_at DESC`,
		job, StatusFailed, StatusFailedPermanent)
}

// Notes lists a job's skipped rows and finished rows that carry a warning,
// newest first.
func (s *Store) Notes(ctx context.Context, job string) ([]Move, error) {
	return s.list(ctx,
		`SELECT `+moveColumns+` FROM moves WHERE job = ? AND note != '' ORDER BY updated_at DESC`, job)
}

func (s *Store) list(ctx context.Context, query string, args ...any) ([]Move, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Move
	for rows.Next() {
		m, err := scanMove(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Counts returns a job's number of rows per step.
func (s *Store) Counts(ctx context.Context, job string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT step, count(*) FROM moves WHERE job = ? GROUP BY step`, job)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var step string
		var n int
		if err := rows.Scan(&step, &n); err != nil {
			return nil, err
		}
		out[step] = n
	}
	return out, rows.Err()
}

// Purge is one row of the purged table: a trashed locked asset whose files
// were deleted, or which was left alone.
type Purge struct {
	Job     string
	AssetID string
	Path    string // as Immich sees it
	Outcome string
	Note    string
	At      int64
}

// Purged reports whether a trashed asset was dealt with already. Without a
// library watcher Immich keeps the row of a deleted file until the next scan,
// and an asset left alone would be warned about on every pass.
func (s *Store) Purged(ctx context.Context, job, assetID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM purged WHERE job = ? AND asset_id = ?`, job, assetID).Scan(&n)
	return n > 0, err
}

func (s *Store) RecordPurge(ctx context.Context, p Purge) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO purged (job, asset_id, path, outcome, note, at) VALUES (?, ?, ?, ?, ?, ?)`,
		p.Job, p.AssetID, p.Path, p.Outcome, p.Note, time.Now().Unix())
	return err
}

// Purges lists a job's purged rows with outcome, newest first.
func (s *Store) Purges(ctx context.Context, job, outcome string) ([]Purge, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT job, asset_id, path, outcome, note, at FROM purged
		  WHERE job = ? AND outcome = ? ORDER BY at DESC`, job, outcome)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Purge
	for rows.Next() {
		var p Purge
		if err := rows.Scan(&p.Job, &p.AssetID, &p.Path, &p.Outcome, &p.Note, &p.At); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
