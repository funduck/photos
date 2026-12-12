package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func lockPass(t *testing.T, l *Locker) LockResult {
	t.Helper()
	res, err := l.Pass(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestDroppedFilesAreLocked(t *testing.T) {
	w := newWorld(t)
	dropped := w.add("Oleg/Locked/scans/a.jpg", "timeline")
	archived := w.add("Oleg/Locked/scans/b.jpg", "archive")
	unlocked := w.add("Oleg/Locked/pixel/c.jpg", "timeline") // unlocked in Immich by hand
	outside := w.add("Oleg/pixel/d.jpg", "timeline")
	acct := &account{w: w, id: "u1"}
	l := NewLocker(newService(t, w, acct))

	if res := lockPass(t, l); res.Locked != 3 || res.Failed != 0 {
		t.Fatalf("result = %+v, want 3 locked", res)
	}
	for _, a := range []*DBAsset{dropped, archived, unlocked} {
		if a.Visibility != "locked" {
			t.Errorf("%s: visibility %s, want locked", a.Path, a.Visibility)
		}
	}
	if outside.Visibility != "timeline" {
		t.Error("locked a photo outside the locked folder")
	}
	if acct.locks != 1 {
		t.Errorf("%d lock requests, want one for the owner", acct.locks)
	}
}

func TestLockLeavesHiddenTrashedAndNested(t *testing.T) {
	w := newWorld(t)
	hidden := w.add("Oleg/Locked/iphone/live.mov", "hidden")
	trashed := w.add("Oleg/Locked/pixel/gone.jpg", "timeline")
	w.trash(trashed, time.Now())
	offline := w.add("Oleg/Locked/pixel/offline.jpg", "timeline")
	offline.IsOffline = true
	nested := w.add("Oleg/pixel/Locked/x.jpg", "timeline") // not right under the user's folder
	acct := &account{w: w, id: "u1"}
	l := NewLocker(newService(t, w, acct))

	if res := lockPass(t, l); res != (LockResult{}) || acct.locks != 0 {
		t.Fatalf("result = %+v, locks %d; want nothing", res, acct.locks)
	}
	for _, a := range []*DBAsset{hidden, trashed, offline, nested} {
		if a.Visibility == "locked" {
			t.Errorf("%s was locked", a.Path)
		}
	}
}

func TestLockOwnerWithoutKeyWarnsOnce(t *testing.T) {
	w := newWorld(t)
	a := w.add("Kate/Locked/phone/a.jpg", "timeline")
	a.OwnerID = "u2"
	s := newService(t, w, &account{w: w, id: "u1"})
	var buf bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&buf, nil))
	l := NewLocker(s)

	for range 2 {
		if res := lockPass(t, l); res.Failed != 1 || res.Locked != 0 {
			t.Fatalf("result = %+v, want 1 failed", res)
		}
	}
	if a.Visibility != "timeline" {
		t.Fatal("locked with someone else's key")
	}
	if n := strings.Count(buf.String(), "no API key"); n != 1 {
		t.Fatalf("warned %d times, want once", n)
	}
}

func TestLockDryRunLogsOnce(t *testing.T) {
	w := newWorld(t)
	a := w.add("Oleg/Locked/scans/a.jpg", "timeline")
	acct := &account{w: w, id: "u1"}
	s := newService(t, w, acct)
	s.cfg.DryRun = true
	var buf bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&buf, nil))
	l := NewLocker(s)

	for range 2 {
		if res := lockPass(t, l); res.Planned != 1 || res.Locked != 0 {
			t.Fatalf("result = %+v, want 1 planned", res)
		}
	}
	if a.Visibility != "timeline" || acct.locks != 0 {
		t.Fatal("dry run locked")
	}
	if n := strings.Count(buf.String(), "would lock"); n != 1 {
		t.Fatalf("logged %d times, want once", n)
	}
}
