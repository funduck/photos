package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockedRel(t *testing.T) {
	for _, tc := range []struct {
		rel, want string
		ok        bool
	}{
		{"Oleg/pixel/a.jpg", "Oleg/Locked/pixel/a.jpg", true},
		{"Kate/kate-samsung/Camera/b.mp4", "Kate/Locked/kate-samsung/Camera/b.mp4", true},
		{"Oleg/a.jpg", "Oleg/Locked/a.jpg", true},
		{"Oleg/Locked/pixel/a.jpg", "", false},
		{"Oleg/Locked/a.jpg", "", false},
		{"a.jpg", "", false},
		// Only the folder right below the user's counts.
		{"Oleg/pixel/Locked/a.jpg", "Oleg/Locked/pixel/Locked/a.jpg", true},
	} {
		got, ok := lockedRel(tc.rel, "Locked")
		if got != tc.want || ok != tc.ok {
			t.Errorf("lockedRel(%q) = %q, %v; want %q, %v", tc.rel, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRelPath(t *testing.T) {
	for _, tc := range []struct {
		p, want string
		ok      bool
	}{
		{"/mnt/media/library/Oleg/a.jpg", "Oleg/a.jpg", true},
		{"/mnt/media/library", "", false},
		{"/mnt/media/library2/a.jpg", "", false},
		{"/mnt/media/library/../x/a.jpg", "", false},
	} {
		got, ok := relPath("/mnt/media/library", tc.p)
		if got != tc.want || ok != tc.ok {
			t.Errorf("relPath(%q) = %q, %v; want %q, %v", tc.p, got, ok, tc.want, tc.ok)
		}
	}
}

func TestFreeTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "a.jpg")

	if got, err := freeTarget(target, "0123456789"); err != nil || got != target {
		t.Fatalf("free target = %q, %v; want %q", got, err, target)
	}
	os.WriteFile(target, nil, 0o644)
	alt := filepath.Join(dir, "a-01234567.jpg")
	if got, err := freeTarget(target, "0123456789"); err != nil || got != alt {
		t.Fatalf("taken target = %q, %v; want %q", got, err, alt)
	}
	os.WriteFile(alt, nil, 0o644)
	if _, err := freeTarget(target, "0123456789"); err == nil {
		t.Fatal("both taken: want an error")
	}
}

func TestMoveFileNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a.jpg"), filepath.Join(dir, "x", "a.jpg")
	os.WriteFile(src, []byte("src"), 0o644)
	os.MkdirAll(filepath.Dir(dst), 0o755)
	os.WriteFile(dst, []byte("dst"), 0o644)

	if err := moveFile(src, dst); err == nil {
		t.Fatal("moved over an existing file")
	}
	if b, _ := os.ReadFile(dst); string(b) != "dst" {
		t.Fatal("existing file was changed")
	}
}
