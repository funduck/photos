package main

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// world fakes Immich: its asset table, admin API and library scan, over a
// real directory standing for $STORAGE_DIR.
type world struct {
	t        *testing.T
	root     string
	lib      Library
	owner    string // the library's owner, who owns what a scan imports
	assets   []*DBAsset
	nextID   int
	scans    int
	noImport bool // the scan takes files offline but imports nothing
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return &world{t: t, root: t.TempDir(), lib: Library{ID: "lib-1", Name: "Oleg"}, owner: "u1"}
}

func (w *world) write(rel string) {
	w.t.Helper()
	p := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(rel), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(w.root, filepath.FromSlash(rel)))
	return err == nil
}

// add creates an asset for an existing file. The IDs are long enough to have
// an 8-character prefix.
func (w *world) add(rel, visibility string) *DBAsset {
	w.nextID++
	a := &DBAsset{
		ID:         "asset-" + strconv.Itoa(w.nextID) + "-0000",
		OwnerID:    w.owner,
		LibraryID:  w.lib.ID,
		Path:       path.Join("/mnt/media/library", rel),
		Visibility: visibility,
		Status:     "active",
	}
	w.assets = append(w.assets, a)
	return a
}

// trash does what deleting a photo from the viewer does.
func (w *world) trash(a *DBAsset, at time.Time) {
	a.Deleted, a.Status, a.TrashedAt = true, "trashed", at
}

func (w *world) Locked(_ context.Context, libraryID string) ([]DBAsset, error) {
	var out []DBAsset
	for _, a := range w.assets {
		if a.LibraryID == libraryID && a.Visibility == "locked" && !a.Deleted {
			out = append(out, *a)
		}
	}
	return out, nil
}

func (w *world) Trashed(_ context.Context, libraryID string, before time.Time) ([]DBAsset, error) {
	var out []DBAsset
	for _, a := range w.assets {
		if a.LibraryID == libraryID && a.Visibility == "locked" && a.Status == "trashed" &&
			!a.IsOffline && !a.TrashedAt.After(before) {
			out = append(out, *a)
		}
	}
	return out, nil
}

func (w *world) ByID(_ context.Context, id string) (DBAsset, bool, error) {
	for _, a := range w.assets {
		if a.ID == id {
			return *a, true, nil
		}
	}
	return DBAsset{}, false, nil
}

func (w *world) ByPath(_ context.Context, libraryID, p string) (DBAsset, bool, error) {
	for _, a := range w.assets {
		if a.LibraryID == libraryID && a.Path == p && !a.Deleted {
			return *a, true, nil
		}
	}
	return DBAsset{}, false, nil
}

func (w *world) Libraries(context.Context) ([]Library, error) { return []Library{w.lib}, nil }
func (w *world) Queues(context.Context) ([]Queue, error)      { return nil, nil }

// ScanLibrary does what Immich's scan does to the asset table: a missing file
// goes offline and to the trash, and a new file, outside hidden folders,
// becomes a timeline asset.
func (w *world) ScanLibrary(_ context.Context, id string) error {
	w.scans++
	for _, a := range w.assets {
		rel, _ := relPath("/mnt/media/library", a.Path)
		if a.LibraryID == id && !a.Deleted && !w.exists(rel) {
			a.IsOffline, a.Deleted = true, true
		}
	}
	if w.noImport {
		return nil
	}
	return filepath.WalkDir(w.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") && p != w.root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(w.root, p)
		if _, found, _ := w.ByPath(context.Background(), id, path.Join("/mnt/media/library", rel)); !found {
			w.add(filepath.ToSlash(rel), "timeline")
		}
		return nil
	})
}

// account fakes one user's API key.
type account struct {
	w     *world
	id    string
	locks int
}

func (a *account) Me(context.Context) (string, error) { return a.id, nil }

func (a *account) Lock(_ context.Context, ids []string) error {
	a.locks++
	for _, id := range ids {
		for _, as := range a.w.assets {
			if as.ID == id {
				as.Visibility = "locked"
			}
		}
	}
	return nil
}

func newService(t *testing.T, w *world, accounts ...AccountAPI) *Service {
	t.Helper()
	cfg := defaultConfig()
	cfg.DryRun = false
	cfg.Paths.Local = w.root
	store, err := OpenStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &Service{
		cfg:      cfg,
		db:       w,
		admin:    w,
		accounts: accounts,
		store:    store,
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:      time.Now,
	}
}

var job = Job{Name: "oleg", Library: "Oleg"}

func pass(t *testing.T, s *Service) PassResult {
	t.Helper()
	res, err := s.Pass(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestPassMovesImportsAndLocks(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/a.jpg")
	w.write("Oleg/pixel/b.jpg")
	old := w.add("Oleg/pixel/a.jpg", "locked")
	w.add("Oleg/pixel/b.jpg", "timeline")
	acct := &account{w: w, id: "u1"}
	s := newService(t, w, acct)

	res := pass(t, s)
	if res.Moved != 1 || res.Locked != 1 || res.Failed != 0 {
		t.Fatalf("result = %+v, want 1 moved, 1 locked", res)
	}
	if w.exists("Oleg/pixel/a.jpg") || !w.exists("Oleg/Locked/pixel/a.jpg") {
		t.Fatal("file was not moved into Oleg/Locked/pixel")
	}
	if !w.exists("Oleg/pixel/b.jpg") {
		t.Fatal("an unlocked photo was moved")
	}
	if !old.IsOffline {
		t.Fatal("old asset is not offline")
	}
	m, _, _ := s.store.Lookup(context.Background(), job.Name, old.ID)
	if m.Step != StepDone || m.NewID == "" || m.Note != "" {
		t.Fatalf("row = %+v, want done with a new ID and no note", m)
	}
	if n, _, _ := w.ByID(context.Background(), m.NewID); n.Visibility != "locked" || n.Path != "/mnt/media/library/Oleg/Locked/pixel/a.jpg" {
		t.Fatalf("new asset = %+v, want locked in the locked folder", n)
	}

	// The new asset is locked but in the locked folder, and the old one is in
	// the trash: nothing more to do, not even a scan.
	if res := pass(t, s); res != (PassResult{}) || w.scans != 1 || acct.locks != 1 {
		t.Fatalf("second pass = %+v, scans %d, locks %d; want nothing", res, w.scans, acct.locks)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/a.jpg")
	old := w.add("Oleg/pixel/a.jpg", "locked")
	s := newService(t, w, &account{w: w, id: "u1"})
	s.cfg.DryRun = true

	if res := pass(t, s); res.Planned != 1 || res.Moved != 0 {
		t.Fatalf("result = %+v, want 1 planned", res)
	}
	if !w.exists("Oleg/pixel/a.jpg") || w.scans != 0 {
		t.Fatal("dry run moved the file or scanned")
	}
	if _, found, _ := s.store.Lookup(context.Background(), job.Name, old.ID); found {
		t.Fatal("dry run wrote state")
	}
}

func TestSkipsWhatCannotBeMoved(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/live.heic")
	w.write("Oleg/pixel/live.mov")
	w.write("loose.jpg")
	w.write("Oleg/Locked/pixel/already.jpg")
	live := w.add("Oleg/pixel/live.heic", "locked")
	live.MotionPath = "/mnt/media/library/Oleg/pixel/live.mov"
	loose := w.add("loose.jpg", "locked")
	already := w.add("Oleg/Locked/pixel/already.jpg", "locked")
	s := newService(t, w, &account{w: w, id: "u1"})

	if res := pass(t, s); res.Skipped != 2 || res.Moved != 0 {
		t.Fatalf("result = %+v, want 2 skipped", res)
	}
	for _, a := range []*DBAsset{live, loose} {
		if m, _, _ := s.store.Lookup(context.Background(), job.Name, a.ID); m.Step != StepSkipped || m.Note == "" {
			t.Errorf("%s: row = %+v, want skipped with a note", a.Path, m)
		}
	}
	if _, found, _ := s.store.Lookup(context.Background(), job.Name, already.ID); found {
		t.Error("an asset already in the locked folder got a row")
	}
	if w.scans != 0 {
		t.Error("scanned with nothing moved")
	}
}

func TestOwnerWithoutKeyIsNotMoved(t *testing.T) {
	w := newWorld(t)
	w.write("Kate/phone/a.jpg")
	a := w.add("Kate/phone/a.jpg", "locked")
	a.OwnerID = "u2"
	s := newService(t, w, &account{w: w, id: "u1"})

	if res := pass(t, s); res.Failed != 1 || res.Moved != 0 {
		t.Fatalf("result = %+v, want 1 failed", res)
	}
	if !w.exists("Kate/phone/a.jpg") {
		t.Fatal("moved a file whose new asset could not be locked")
	}
	if _, found, _ := s.store.Lookup(context.Background(), job.Name, a.ID); found {
		t.Fatal("recorded it; it should be picked up once a key is added")
	}
}

func TestNameClashGetsIDSuffix(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/a.jpg")
	w.write("Oleg/Locked/pixel/a.jpg")
	w.add("Oleg/Locked/pixel/a.jpg", "locked")
	old := w.add("Oleg/pixel/a.jpg", "locked")
	s := newService(t, w, &account{w: w, id: "u1"})

	pass(t, s)
	want := "Oleg/Locked/pixel/a-" + old.ID[:8] + ".jpg"
	if !w.exists(want) || !w.exists("Oleg/Locked/pixel/a.jpg") {
		t.Fatalf("want both the existing file and %s", want)
	}
}

func TestResumesAfterCrashBetweenRenameAndRecord(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/a.jpg")
	old := w.add("Oleg/pixel/a.jpg", "locked")
	s := newService(t, w, &account{w: w, id: "u1"})
	ctx := context.Background()

	err := s.store.Insert(ctx, Move{Job: job.Name, AssetID: old.ID, OwnerID: "u1", Step: StepDiscovered,
		OldPath: old.Path, NewPath: "/mnt/media/library/Oleg/Locked/pixel/a.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	if err := moveFile(filepath.Join(w.root, "Oleg/pixel/a.jpg"), filepath.Join(w.root, "Oleg/Locked/pixel/a.jpg")); err != nil {
		t.Fatal(err)
	}

	if res := pass(t, s); res.Moved != 1 || res.Locked != 1 {
		t.Fatalf("result = %+v, want the move resumed and locked", res)
	}
}

func TestNotImportedIsRetried(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/a.jpg")
	old := w.add("Oleg/pixel/a.jpg", "locked")
	w.noImport = true
	s := newService(t, w, &account{w: w, id: "u1"})

	if res := pass(t, s); res.Failed != 1 {
		t.Fatalf("result = %+v, want 1 failed", res)
	}
	m, _, _ := s.store.Lookup(context.Background(), job.Name, old.ID)
	if m.Step != StepMoved || m.Status != StatusFailed || m.NextRetry == 0 {
		t.Fatalf("row = %+v, want moved and waiting to retry", m)
	}

	// Once the backoff is over, the next pass scans again and finishes.
	w.noImport = false
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if res := pass(t, s); res.Locked != 1 {
		t.Fatalf("retry = %+v, want 1 locked", res)
	}
}

func TestEmptyDataSkipsThePass(t *testing.T) {
	w := newWorld(t)
	s := newService(t, w, &account{w: w, id: "u1"})
	if _, err := s.Pass(context.Background(), job); err == nil {
		t.Fatal("pass ran on an empty (unmounted) data dir")
	}
}

// A motion photo (Pixel .MP.jpg) is one file: Immich keeps the extracted
// video in its own storage, and extracts it again from the moved file.
func TestEmbeddedMotionPhotoIsMoved(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/PXL_1.MP.jpg")
	a := w.add("Oleg/pixel/PXL_1.MP.jpg", "locked")
	a.MotionPath = "/data/encoded-video/u1/aa/bb/x-MP.mp4"
	s := newService(t, w, &account{w: w, id: "u1"})

	if res := pass(t, s); res.Moved != 1 || res.Locked != 1 || res.Skipped != 0 {
		t.Fatalf("result = %+v, want moved and locked", res)
	}
	if !w.exists("Oleg/Locked/pixel/PXL_1.MP.jpg") {
		t.Fatal("motion photo was not moved")
	}
}

func TestTrashedLockedPhotoIsDeletedAfterDelay(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/Locked/pixel/old.jpg")
	w.write("Oleg/Locked/pixel/old.jpg.xmp")
	w.write("Oleg/Locked/pixel/new.jpg")
	w.write("Oleg/pixel/keep.jpg")
	old := w.add("Oleg/Locked/pixel/old.jpg", "locked")
	recent := w.add("Oleg/Locked/pixel/new.jpg", "locked")
	w.add("Oleg/pixel/keep.jpg", "timeline")
	w.trash(old, time.Now().Add(-2*time.Hour))
	w.trash(recent, time.Now().Add(-time.Minute))
	s := newService(t, w, &account{w: w, id: "u1"})

	if res := pass(t, s); res.Deleted != 1 || res.Failed != 0 {
		t.Fatalf("result = %+v, want 1 deleted", res)
	}
	if w.exists("Oleg/Locked/pixel/old.jpg") || w.exists("Oleg/Locked/pixel/old.jpg.xmp") {
		t.Fatal("trashed photo or its sidecar is still on disk")
	}
	if !w.exists("Oleg/Locked/pixel/new.jpg") {
		t.Fatal("deleted a photo trashed less than trash_delay ago")
	}
	if !w.exists("Oleg/pixel/keep.jpg") {
		t.Fatal("deleted an unrelated photo")
	}

	// Without a watcher the row stays until a scan: it is not counted again.
	if res := pass(t, s); res.Deleted != 0 {
		t.Fatalf("second pass = %+v, want nothing deleted", res)
	}
}

func TestTrashedLockedPhotoOutsideLockedDirIsLeft(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/live.heic")
	a := w.add("Oleg/pixel/live.heic", "locked")
	w.trash(a, time.Now().Add(-2*time.Hour))
	s := newService(t, w, &account{w: w, id: "u1"})

	if res := pass(t, s); res.Deleted != 0 {
		t.Fatalf("result = %+v, want nothing deleted", res)
	}
	if !w.exists("Oleg/pixel/live.heic") {
		t.Fatal("deleted a file outside the locked folder")
	}
	left, _ := s.store.Purges(context.Background(), job.Name, PurgeLeft)
	if len(left) != 1 || left[0].AssetID != a.ID || left[0].Note == "" {
		t.Fatalf("left = %+v, want the asset recorded with a note", left)
	}
}

func TestRestoredPhotoIsNotDeleted(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/Locked/pixel/a.jpg")
	a := w.add("Oleg/Locked/pixel/a.jpg", "locked")
	w.trash(a, time.Now().Add(-2*time.Hour))
	s := newService(t, w, &account{w: w, id: "u1"})
	// Restored between the listing and the delete.
	s.db = restoringDB{w, a}

	if res := pass(t, s); res.Deleted != 0 || res.Failed != 0 {
		t.Fatalf("result = %+v, want nothing deleted", res)
	}
	if !w.exists("Oleg/Locked/pixel/a.jpg") {
		t.Fatal("deleted a restored photo")
	}
	if done, _ := s.store.Purged(context.Background(), job.Name, a.ID); done {
		t.Fatal("recorded a restored photo")
	}
}

// restoringDB restores asset as soon as the trash has been listed.
type restoringDB struct {
	*world
	asset *DBAsset
}

func (r restoringDB) Trashed(ctx context.Context, libraryID string, before time.Time) ([]DBAsset, error) {
	out, err := r.world.Trashed(ctx, libraryID, before)
	r.asset.Deleted, r.asset.Status, r.asset.TrashedAt = false, "active", time.Time{}
	return out, err
}

func TestDryRunDeletesNothingTrashed(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/Locked/pixel/a.jpg")
	a := w.add("Oleg/Locked/pixel/a.jpg", "locked")
	w.trash(a, time.Now().Add(-2*time.Hour))
	s := newService(t, w, &account{w: w, id: "u1"})
	s.cfg.DryRun = true

	if res := pass(t, s); res.Planned != 1 || res.Deleted != 0 {
		t.Fatalf("result = %+v, want 1 planned", res)
	}
	if !w.exists("Oleg/Locked/pixel/a.jpg") {
		t.Fatal("dry run deleted the file")
	}
	if done, _ := s.store.Purged(context.Background(), job.Name, a.ID); done {
		t.Fatal("dry run wrote state")
	}
}

func TestTrashedPhotoAlreadyGoneIsRecorded(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/other.jpg") // keeps the data dir looking mounted
	a := w.add("Oleg/Locked/pixel/gone.jpg", "locked")
	w.trash(a, time.Now().Add(-2*time.Hour))
	s := newService(t, w, &account{w: w, id: "u1"})

	if res := pass(t, s); res.Deleted != 1 || res.Failed != 0 {
		t.Fatalf("result = %+v, want it counted as deleted", res)
	}
}
