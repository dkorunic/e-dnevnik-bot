// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package main

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
)

// archivedUsers counts archive rows per user.
func archivedUsers(t *testing.T, path string) map[string]int {
	t.Helper()

	db, err := sql.Open("sqlite", sqlitedb.DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rs, err := db.QueryContext(t.Context(), `SELECT username, count(*) FROM events GROUP BY username`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()

	out := map[string]int{}

	for rs.Next() {
		var (
			u string
			n int
		)

		if err := rs.Scan(&u, &n); err != nil {
			t.Fatal(err)
		}

		out[u] = n
	}

	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}

	return out
}

// TestMsgDedupArchivesEverythingScraped: the archive is fed before dedup, so a
// silent first run, an already flagged event and a suppressed code are all
// recorded (an earlier attempt wrote only forwarded events, which left existing
// installs empty), while a failed user's partial scrape is not.
// Not parallel: mutates package-level flag pointers.
func TestMsgDedupArchivesEverythingScraped(t *testing.T) {
	setRelevancePeriod(t, 0)
	setReadingList(t, false)

	dir := t.TempDir()
	archivePath := filepath.Join(dir, "archive.sqlite")
	eDB := reopen(t, filepath.Join(dir, "dedup.db"))

	failed := &userSet{}
	failed.add("b@skole.hr")

	sr := &seedRun{failed: failed, archive: archivePath, users: []string{"a@skole.hr", "b@skole.hr"}}

	reading := userGrade("a@skole.hr", "Lektira")
	reading.Code = msgtypes.Reading

	scraped := []msgtypes.Message{
		userGrade("a@skole.hr", "Matematika"),
		reading,
		userGrade("b@skole.hr", "Matematika"),
	}

	// First run: seeds, forwards nothing.
	if got := runDedupSeeded(t, eDB, sr, scraped...); len(got) != 0 {
		t.Fatalf("first run forwarded %d, want 0", len(got))
	}

	if got := archivedUsers(t, archivePath); got["a@skole.hr"] != 2 || got["b@skole.hr"] != 0 {
		t.Fatalf("archived %v after a first run, want a@ 2 and failed b@ none", got)
	}

	// Already flagged now: still archived (upserted), not duplicated.
	runDedupSeeded(t, eDB, sr, scraped...)

	if got := archivedUsers(t, archivePath); got["a@skole.hr"] != 2 {
		t.Errorf("archived %v after a repeat, want a@ still 2", got)
	}
}

// TestArchiveDatesGrades: grades and readings carry no Timestamp, only a
// year-less "D.M." first field, so the archive would leave them undated.
func TestArchiveDatesGrades(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.sqlite")
	sr := &seedRun{failed: &userSet{}, archive: path}

	undated := userGrade("a@skole.hr", "Likovni")
	undated.Fields[0] = ""

	reading := userGrade("a@skole.hr", "Hrvatski jezik")
	reading.Code = msgtypes.Reading

	archiveEvents(t.Context(), sr, []msgtypes.Message{userGrade("a@skole.hr", "Matematika"), reading, undated})

	db, err := sql.Open("sqlite", sqlitedb.DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var dated, undatedN int
	if err := db.QueryRowContext(t.Context(),
		`SELECT count(*) FILTER (WHERE event_date = date('now', 'localtime')), count(*) FILTER (WHERE event_date IS NULL) FROM events`,
	).Scan(&dated, &undatedN); err != nil {
		t.Fatal(err)
	}

	if dated != 2 || undatedN != 1 {
		t.Errorf("dated %d (want 2, today) and undated %d (want 1: a blank date stays NULL)", dated, undatedN)
	}
}

// TestWithGradeDateSchoolYear: the year follows the school year of the first
// sighting, so a reading planned months ahead stays ahead.
func TestWithGradeDateSchoolYear(t *testing.T) {
	t.Parallel()

	dec := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	jul := time.Date(2027, 7, 1, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		now   time.Time
		code  msgtypes.EventCode
		field string
		want  string
	}{
		{dec, msgtypes.Grade, "15.9.", "2026-09-15"},
		{dec, msgtypes.Reading, "20.5.", "2027-05-20"},
		{jul, msgtypes.Grade, "15.9.", "2026-09-15"},
		{jul, msgtypes.Grade, "10.6.", "2027-06-10"},
		{dec, msgtypes.Grade, "29.2.", ""}, // 2027 is no leap year
		{dec, msgtypes.Grade, "nije", ""},  // unreadable stays undated
		{dec, msgtypes.Note, "15.9.", ""},  // notes carry no date column
	} {
		g := withGradeDate(msgtypes.Message{Code: tc.code, Fields: []string{tc.field}}, tc.now)

		got := ""
		if !g.Timestamp.IsZero() {
			got = g.Timestamp.Format(time.DateOnly)
		}

		if got != tc.want {
			t.Errorf("%v %q seen %v = %q, want %q", tc.code, tc.field, tc.now.Format(time.DateOnly), got, tc.want)
		}
	}
}
