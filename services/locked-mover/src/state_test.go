package main

import (
	"context"
	"path/filepath"
	"testing"
)

// Older versions imported and locked in the move loop. Their unfinished rows
// are done: the lock loop locks what they left.
func TestMigrationFinishesImportAndLockSteps(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	s, err := OpenStore(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"moved", "imported", "discovered"} {
		if err := s.Insert(ctx, Move{Job: "j", AssetID: id, OwnerID: "u1", Step: StepDiscovered, OldPath: "/x/" + id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`UPDATE moves SET step = asset_id, status = 'failed', attempts = 2 WHERE asset_id != 'discovered'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = OpenStore(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, want := range map[string]string{"moved": StepDone, "imported": StepDone, "discovered": StepDiscovered} {
		m, _, err := s.Lookup(ctx, "j", id)
		if err != nil {
			t.Fatal(err)
		}
		if m.Step != want || (want == StepDone && (m.Status != StatusOK || m.Attempts != 0)) {
			t.Errorf("%s: row = %+v, want step %s", id, m, want)
		}
	}
}
