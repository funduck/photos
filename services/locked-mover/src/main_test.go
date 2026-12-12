package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// After a run of failed passes, the first one that works is logged once.
func TestRecoveryIsLogged(t *testing.T) {
	w := newWorld(t)
	w.write("Oleg/pixel/a.jpg")
	s := newService(t, w, &account{w: w, id: "u1"})
	s.cfg.Jobs = []Job{job}
	var buf bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&buf, nil))
	l := NewLocker(s)
	ctx := context.Background()

	w.down = errors.New("connection refused")
	for range 2 {
		passAll(ctx, s)
		lockAll(ctx, l, s.log)
	}
	w.down = nil
	for range 2 {
		passAll(ctx, s)
		lockAll(ctx, l, s.log)
	}

	out := buf.String()
	for msg, want := range map[string]int{
		`msg="pass failed"`:           2,
		`msg="lock pass failed"`:      2,
		`msg="pass works again"`:      1,
		`msg="lock pass works again"`: 1,
	} {
		if n := strings.Count(out, msg); n != want {
			t.Errorf("%s logged %d times, want %d\n%s", msg, n, want, out)
		}
	}
}

func TestOnlyConnectErrorsAreRetried(t *testing.T) {
	if !retryableDBError(fmt.Errorf("check privileges on asset: %w", &pgconn.ConnectError{})) {
		t.Error("a connect error is not retried")
	}
	if retryableDBError(errors.New("db_url's role can write to asset")) {
		t.Error("a config error is retried")
	}
}
