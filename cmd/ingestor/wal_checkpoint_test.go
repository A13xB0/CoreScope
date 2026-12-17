package main

import (
	"database/sql"
	"os"
	"testing"
	"time"
)

// holdOldSnapshot opens a read-only connection, as the server does, and
// starts a read on the database as it is now. The returned func ends it.
func holdOldSnapshot(t *testing.T, path string) func() {
	t.Helper()
	ro, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	ro.SetMaxOpenConns(1)
	tx, err := ro.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM transmissions").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return func() {
		tx.Rollback()
		ro.Close()
	}
}

// growWAL writes rows through the store's connection so the WAL holds frames
// the old snapshot does not see.
func growWAL(t *testing.T, s *Store) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if _, err := s.db.Exec(`INSERT INTO transmissions (raw_hex, hash, first_seen) VALUES ('00', ?, '2026-12-17T00:00:00Z')`,
			"walcheck"+time.Now().Format("150405.000000000")+string(rune('a'+i%26))); err != nil {
			t.Fatal(err)
		}
	}
}

func walSize(t *testing.T, s *Store) int64 {
	t.Helper()
	fi, err := os.Stat(s.path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// A reader on an older snapshot blocks a checkpoint whose wait is shorter
// than the read: the WAL stays. This is what the 5 s busy_timeout did on prod.
func TestCheckpointBlockedByLongerReader(t *testing.T) {
	s := newTestStore(t)
	done := holdOldSnapshot(t, s.path)
	defer done()
	growWAL(t, s)

	if _, blocked := s.checkpointWithin(200 * time.Millisecond); !blocked {
		t.Fatal("checkpoint with a reader on an older snapshot should report blocked")
	}
	if walSize(t, s) == 0 {
		t.Fatal("blocked checkpoint should leave the WAL in place")
	}
}

// A wait that outlasts the reader resets the WAL to zero bytes, and the
// connection's busy_timeout is back to its normal value afterwards.
func TestCheckpointWaitsOutTheReader(t *testing.T) {
	s := newTestStore(t)
	done := holdOldSnapshot(t, s.path)
	growWAL(t, s)
	if walSize(t, s) == 0 {
		t.Fatal("test setup: expected WAL frames")
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		done()
	}()

	start := time.Now()
	if _, blocked := s.checkpointWithin(10 * time.Second); blocked {
		t.Fatalf("checkpoint should wait the reader out (after %v)", time.Since(start))
	}
	if waited := time.Since(start); waited < 400*time.Millisecond {
		t.Errorf("checkpoint returned after %v, before the reader ended", waited)
	}
	if got := walSize(t, s); got != 0 {
		t.Errorf("WAL is %d bytes after TRUNCATE, want 0", got)
	}

	var timeout int
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != 5000 {
		t.Errorf("busy_timeout after checkpoint = %d, want 5000 restored", timeout)
	}
}

func TestWalCheckpointDue(t *testing.T) {
	for _, c := range []struct {
		since time.Duration
		wal   int64
		want  bool
	}{
		{10 * time.Minute, 0, false},
		{10 * time.Minute, walCheckpointBytes - 1, false},
		{10 * time.Minute, walCheckpointBytes, true},
		{time.Hour, 0, true},
	} {
		if got := walCheckpointDue(c.since, c.wal); got != c.want {
			t.Errorf("walCheckpointDue(%v, %d) = %v, want %v", c.since, c.wal, got, c.want)
		}
	}
}
