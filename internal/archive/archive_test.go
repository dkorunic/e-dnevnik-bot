// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package archive_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/archive"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
)

type row struct {
	code, subject, fields, firstSeen, lastSeen string
	class, date, average                       sql.NullString
}

func upsert(t *testing.T, path string, now time.Time, events ...msgtypes.Message) {
	t.Helper()

	a, err := archive.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.Upsert(t.Context(), events, now); err != nil {
		t.Fatal(err)
	}

	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}

func rows(t *testing.T, path string) []row {
	t.Helper()

	db, err := sql.Open("sqlite", sqlitedb.DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rs, err := db.QueryContext(t.Context(),
		`SELECT code, subject, class, event_date, fields, average, first_seen, last_seen FROM events ORDER BY first_seen, fields`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()

	var out []row

	for rs.Next() {
		var r row
		if err := rs.Scan(&r.code, &r.subject, &r.class, &r.date, &r.fields, &r.average, &r.firstSeen, &r.lastSeen); err != nil {
			t.Fatal(err)
		}

		out = append(out, r)
	}

	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}

	return out
}

var (
	t1 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 = t1.Add(time.Hour)
)

func grade(subject, class, value, average string) msgtypes.Message {
	return msgtypes.Message{
		Username:     "u@skole.hr",
		Code:         msgtypes.Grade,
		Subject:      subject,
		Class:        class,
		Average:      average,
		Timestamp:    time.Date(2026, 11, 28, 0, 0, 0, 0, time.Local),
		Descriptions: []string{"Datum", "Ocjena"},
		Fields:       []string{"28.11.", value},
	}
}

func TestUpsertSecondSightingAdvancesLastSeen(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "a.sqlite")

	upsert(t, path, t1, grade("Matematika", "", "5", "4,50"))
	upsert(t, path, t2, grade("Matematika", "", "5", "4,67"))

	got := rows(t, path)
	if len(got) != 1 {
		t.Fatalf("got %d rows, want 1", len(got))
	}

	r := got[0]
	if r.firstSeen != "2026-12-01T10:00:00Z" || r.lastSeen != "2026-12-01T11:00:00Z" {
		t.Errorf("seen = %v..%v, want first sighting kept and last advanced", r.firstSeen, r.lastSeen)
	}

	if r.average.String != "4,67" {
		t.Errorf("average = %q, want the latest", r.average.String)
	}

	if r.code != "grade" || r.date.String != "2026-11-28" || r.fields != `[["Datum","28.11."],["Ocjena","5"]]` {
		t.Errorf("row = %+v", r)
	}
}

func TestUpsertChangedContentKeepsOldRow(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "a.sqlite")

	upsert(t, path, t1, grade("Matematika", "", "4", ""))
	upsert(t, path, t2, grade("Matematika", "", "5", ""))

	got := rows(t, path)
	if len(got) != 2 {
		t.Fatalf("got %d rows, want the superseded one kept", len(got))
	}

	if got[0].lastSeen != "2026-12-01T10:00:00Z" {
		t.Errorf("superseded row last_seen = %v, want its last sighting", got[0].lastSeen)
	}

	if got[0].average.Valid {
		t.Error("empty average should be NULL")
	}
}

func TestUpsertClassCountChangeIsSameRow(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "a.sqlite")

	exam := func(subject string) msgtypes.Message {
		return msgtypes.Message{
			Username: "u@skole.hr", Code: msgtypes.Exam, Subject: subject, Class: "7.a",
			Descriptions: []string{"Predmet", "Opis"}, Fields: []string{subject, "Ispit"},
		}
	}

	upsert(t, path, t1, grade("Matematika", "7.a", "5", ""), exam("Fizika"))
	upsert(t, path, t2, grade("Matematika / 7.a", "7.a", "5", ""), exam("Fizika / 7.a"))

	got := rows(t, path)
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2: a second class must not duplicate history", len(got))
	}

	for _, r := range got {
		if r.lastSeen != "2026-12-01T11:00:00Z" || r.class.String != "7.a" {
			t.Errorf("row = %+v, want seen again and class kept", r)
		}

		if r.code == "exam" && (r.subject != "Fizika" || r.date.Valid) {
			t.Errorf("exam row = %+v, want bare subject and NULL date", r)
		}
	}
}

func TestOpenIsPrivate(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "a.sqlite")
	upsert(t, path, t1)

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600: the archive holds children's data", fi.Mode().Perm())
	}
}

// TestUpsertSameRowNextYearIsNewRow: grade and reading fields carry no year
// and the archive never expires, so the date must be identity or next year's
// identical grade merges into this year's row and is lost.
func TestUpsertSameRowNextYearIsNewRow(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "a.sqlite")

	thisYear := grade("Matematika", "", "5", "")
	nextYear := thisYear
	nextYear.Timestamp = thisYear.Timestamp.AddDate(1, 0, 0)

	upsert(t, path, t1, thisYear)
	upsert(t, path, t2, nextYear)

	if got := rows(t, path); len(got) != 2 {
		t.Fatalf("got %d rows, want 2: a year apart is a different grade", len(got))
	}
}
