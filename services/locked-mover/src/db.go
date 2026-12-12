package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// DBAsset is the subset of a row of Immich's asset table used here.
type DBAsset struct {
	ID         string
	OwnerID    string
	LibraryID  string
	Path       string // originalPath, as Immich sees it
	Visibility string // timeline, archive, hidden or locked
	IsOffline  bool
	Deleted    bool      // deletedAt is set: trashed, which an offline asset also is
	Status     string    // active, trashed or deleted (trash emptied, removal queued)
	TrashedAt  time.Time // deletedAt, or zero
	// MotionPath is the originalPath of a live photo's video part, or "". A
	// motion photo (Pixel .MP.jpg) has the video embedded, and Immich extracts
	// it into its own storage, so its path is outside the library.
	MotionPath string
}

// ImmichDB reads Immich's asset table. An API key cannot see locked assets,
// so this is the only way to find them. It connects as a role that can only
// read that table, created by ../db-role.sql.
type ImmichDB struct {
	db *sql.DB
}

// OpenImmichDB connects and checks the table, and refuses a role that could
// change it: this service has no reason to write to Immich's database.
func OpenImmichDB(ctx context.Context, dsn string) (*ImmichDB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	d := &ImmichDB{db: db}
	if err := d.check(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
}

// WaitImmichDB is OpenImmichDB that waits while the database can't be
// reached: after a reboot this container often starts before Postgres does,
// or while it is still starting up. Any other error, such as a role that can
// write, is returned at once. The wait is logged when it starts, every
// logEvery while it lasts, and when it ends.
func WaitImmichDB(ctx context.Context, dsn string, log *slog.Logger, logEvery time.Duration) (*ImmichDB, error) {
	start := time.Now()
	var lastLog time.Time
	wait := 2 * time.Second
	for {
		d, err := OpenImmichDB(ctx, dsn)
		if err == nil {
			if !lastLog.IsZero() {
				log.Info("immich db reachable", "waited", time.Since(start).Round(time.Second))
			}
			return d, nil
		}
		if !retryableDBError(err) {
			return nil, err
		}
		if time.Since(lastLog) >= logEvery {
			log.Warn("immich db not reachable yet, waiting", "waited", time.Since(start).Round(time.Second), "err", err)
			lastLog = time.Now()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

// retryableDBError reports whether err is a failure to connect: the host
// can't be resolved or reached, or Postgres is still starting up. pgx wraps
// all of those in a ConnectError.
func retryableDBError(err error) bool {
	var ce *pgconn.ConnectError
	return errors.As(err, &ce)
}

func (d *ImmichDB) Close() error { return d.db.Close() }

func (d *ImmichDB) check(ctx context.Context) error {
	var canWrite bool
	err := d.db.QueryRowContext(ctx,
		`SELECT has_table_privilege(current_user, 'asset', 'INSERT, UPDATE, DELETE, TRUNCATE')`,
	).Scan(&canWrite)
	if err != nil {
		return fmt.Errorf("check privileges on asset: %w", err)
	}
	if canWrite {
		return errors.New("db_url's role can write to asset: connect as locked_mover_ro, the read-only role db-role.sh creates")
	}

	rows, err := d.db.QueryContext(ctx, `SELECT `+assetColumns+assetFrom+` LIMIT 0`)
	if err != nil {
		if strings.Contains(err.Error(), "permission denied") {
			return fmt.Errorf("read asset: %w (was the table recreated, e.g. by a restore? run db-role.sh again)", err)
		}
		return fmt.Errorf("read asset (has Immich's schema changed?): %w", err)
	}
	return rows.Close()
}

// Every query reads the same columns, with each asset joined to its live
// photo video part, if any.
const (
	assetColumns = `a.id::text, a."ownerId"::text, a."libraryId"::text, a."originalPath", a.visibility::text,
	a."isOffline", a."deletedAt" IS NOT NULL, a.status::text, a."deletedAt", coalesce(m."originalPath", '')`
	assetFrom = ` FROM asset a LEFT JOIN asset m ON m.id = a."livePhotoVideoId"`
)

// Locked lists the library's locked assets that are not in the trash.
func (d *ImmichDB) Locked(ctx context.Context, libraryID string) ([]DBAsset, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+assetColumns+assetFrom+`
		  WHERE a."libraryId" = $1 AND a.visibility = 'locked' AND a."deletedAt" IS NULL
		  ORDER BY a."originalPath"`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []DBAsset
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Trashed lists the library's locked assets that went to the trash before
// before and are still online. Locked assets are trashed only by deleting one
// from the photo viewer; the Trash page does not show them.
func (d *ImmichDB) Trashed(ctx context.Context, libraryID string, before time.Time) ([]DBAsset, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+assetColumns+assetFrom+`
		  WHERE a."libraryId" = $1 AND a.visibility = 'locked' AND a.status = 'trashed'
		    AND NOT a."isOffline" AND a."deletedAt" <= $2
		  ORDER BY a."originalPath"`, libraryID, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []DBAsset
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ByID returns an asset by ID, trashed or not.
func (d *ImmichDB) ByID(ctx context.Context, id string) (DBAsset, bool, error) {
	a, err := scanAsset(d.db.QueryRowContext(ctx,
		`SELECT `+assetColumns+assetFrom+` WHERE a.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return DBAsset{}, false, nil
	}
	return a, err == nil, err
}

// InLocked lists the library's assets in a user's locked folder that are on
// the timeline or archived, so not locked yet, and not in the trash or
// offline. A live photo's video part is hidden and stays as it is. LIKE's %
// can span folders, so the caller checks each path with inLocked.
func (d *ImmichDB) InLocked(ctx context.Context, libraryID, root, lockedDir string) ([]DBAsset, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+assetColumns+assetFrom+`
		  WHERE a."libraryId" = $1 AND a.visibility IN ('timeline', 'archive')
		    AND a."deletedAt" IS NULL AND NOT a."isOffline"
		    AND a."originalPath" LIKE $2 ESCAPE '\'
		  ORDER BY a."originalPath"`, libraryID, likeEscape(root)+"/%/"+likeEscape(lockedDir)+"/%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []DBAsset
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// likeEscape makes s match itself in a LIKE pattern with ESCAPE '\'.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func scanAsset(r interface{ Scan(...any) error }) (DBAsset, error) {
	var a DBAsset
	var libraryID sql.NullString
	var trashedAt sql.NullTime
	err := r.Scan(&a.ID, &a.OwnerID, &libraryID, &a.Path, &a.Visibility, &a.IsOffline, &a.Deleted,
		&a.Status, &trashedAt, &a.MotionPath)
	a.LibraryID, a.TrashedAt = libraryID.String, trashedAt.Time
	return a, err
}
