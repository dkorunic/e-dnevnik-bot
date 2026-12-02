// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

// Package archive keeps every scraped event as a readable SQLite row, for the
// user's own analysis (--archive). It is a mirror of what the portal shows, not
// an alert log: rows are upserted on every sighting, independently of dedup.
package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
)

var (
	ErrOpen   = errors.New("could not open archive database")
	ErrUpsert = errors.New("could not write archive rows")
)

const schema = `
CREATE TABLE IF NOT EXISTS events (
	id         BLOB PRIMARY KEY,
	username   TEXT NOT NULL,
	code       TEXT NOT NULL,
	subject    TEXT NOT NULL,
	class      TEXT,
	event_date TEXT,
	fields     TEXT NOT NULL,
	average    TEXT,
	first_seen TEXT NOT NULL,
	last_seen  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_user_date ON events(username, event_date);
`

const upsert = `
INSERT INTO events (id, username, code, subject, class, event_date, fields, average, first_seen, last_seen)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET last_seen = excluded.last_seen, average = excluded.average
`

// seenLayout is UTC so that last_seen compares correctly as text across DST.
const seenLayout = "2006-01-02T15:04:05Z"

// DB is an open archive.
type DB struct {
	db *sql.DB
}

// Open opens or creates the archive at path, private to this user: it holds
// children's grades and teachers' notes.
func Open(ctx context.Context, path string) (*DB, error) {
	sqlitedb.PrepareFile(path)

	db, err := sql.Open("sqlite", sqlitedb.DSN(path))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOpen, err)
	}

	if _, err = db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("%w: %w", ErrOpen, err)
	}

	return &DB{db: db}, nil
}

// Close closes the archive.
func (a *DB) Close() error {
	return a.db.Close()
}

// Upsert records events as seen at now, in one transaction. A known event only
// advances last_seen and the average, so a row whose content changed on the
// portal stays behind with its last sighting: that is the edit history.
func (a *DB) Upsert(ctx context.Context, events []msgtypes.Message, now time.Time) (err error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUpsert, err)
	}

	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	stmt, err := tx.PrepareContext(ctx, upsert)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUpsert, err)
	}

	defer stmt.Close()

	seen := now.UTC().Format(seenLayout)

	for _, g := range events {
		subject, fields := canonical(g)

		pairs, err := json.Marshal(fieldPairs(g.Descriptions, fields))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrUpsert, err)
		}

		if _, err = stmt.ExecContext(ctx,
			eventID(g, subject, fields), g.Username, codeName(g.Code), subject,
			nullable(g.Class), eventDate(g.Timestamp), string(pairs), nullable(g.Average), seen, seen,
		); err != nil {
			return fmt.Errorf("%w: %w", ErrUpsert, err)
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("%w: %w", ErrUpsert, err)
	}

	return nil
}

// canonical strips the class suffix a Subject carries only while its user has
// several active classes (cf. classAliases in main), so gaining or finishing a
// class does not duplicate every row.
func canonical(g msgtypes.Message) (string, []string) {
	if g.Class == "" {
		return g.Subject, g.Fields
	}

	subject := strings.TrimSuffix(g.Subject, " / "+g.Class)
	fields := g.Fields

	// An exam repeats its subject as the first field.
	if subject != g.Subject && g.Code == msgtypes.Exam && len(fields) > 0 && fields[0] == g.Subject {
		fields = slices.Concat([]string{subject}, fields[1:])
	}

	return subject, fields
}

// eventID separates its inputs with 0x00, which never occurs in portal text,
// so a boundary shift cannot collide. The date is identity: grade and reading
// fields carry no year and the archive never expires, so without it next
// year's identical grade would merge into this year's row.
func eventID(g msgtypes.Message, subject string, fields []string) []byte {
	h := sha256.New()

	var date string
	if !g.Timestamp.IsZero() {
		date = g.Timestamp.Format(time.DateOnly)
	}

	for _, s := range append([]string{g.Username, codeName(g.Code), subject, date}, fields...) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}

	return h.Sum(nil)
}

// fieldPairs keeps order and duplicate labels, which a JSON object would not.
func fieldPairs(descriptions, fields []string) [][2]string {
	pairs := make([][2]string, len(fields))

	for i, f := range fields {
		if i < len(descriptions) {
			pairs[i][0] = descriptions[i]
		}

		pairs[i][1] = f
	}

	return pairs
}

// codeName is the config-facing name, readable where the ordinal is not.
func codeName(code msgtypes.EventCode) string {
	for name, c := range msgtypes.EventCodeNames {
		if c == code {
			return name
		}
	}

	return strconv.Itoa(int(code))
}

func eventDate(t time.Time) any {
	if t.IsZero() {
		return nil
	}

	return t.Format(time.DateOnly)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}

	return s
}
