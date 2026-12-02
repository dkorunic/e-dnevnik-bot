// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"slices"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/archive"
	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
)

// archiveEvents upserts the cycle's scraped events into the --archive file.
//
// Fed from every scraped event, never from dedup's forward decision: first-run,
// already flagged, stale and suppressed events are history too, and an install
// that enables --archive late fills it on its first cycle. A user whose scrape
// failed is left out, so their rows' last_seen does not move on a partial view.
//
// Failure only warns. The portal re-serves the school year every cycle, so the
// next one writes the same rows; alerts must not wait on an optional mirror.
func archiveEvents(ctx context.Context, sr *seedRun, events []msgtypes.Message) {
	if sr.archive == "" || ctx.Err() != nil {
		return
	}

	events = slices.DeleteFunc(events, func(g msgtypes.Message) bool { return sr.failed.has(g.Username) })
	if len(events) == 0 {
		return
	}

	a, err := archive.Open(ctx, sr.archive)
	if err != nil {
		logger.Warn().Msgf("Unable to open event archive, retrying next cycle: %v", err)

		return
	}

	defer func() {
		if err := a.Close(); err != nil {
			logger.Warn().Msgf("Unable to close event archive: %v", err)
		}
	}()

	now := time.Now()

	for i := range events {
		events[i] = withGradeDate(events[i], now)
	}

	if err := a.Upsert(ctx, events, now); err != nil {
		logger.Warn().Msgf("Unable to write event archive, retrying next cycle: %v", err)

		return
	}

	logger.Debug().Msgf("Archived %d events", len(events))
}

// withGradeDate dates a grade or reading from its year-less "D.M." first field
// ("Datum", "Obrađeno (kada)"): neither carries a Timestamp. The portal shows
// only the current school year, so September onwards is the year it started
// and the rest the next; unlike resolveHRYear, this keeps a reading planned
// months ahead in the future. The archive writes event_date only on insert, so
// the school year is that of the first sighting. A blank or unreadable date
// stays undated.
func withGradeDate(g msgtypes.Message, now time.Time) msgtypes.Message {
	if (g.Code != msgtypes.Grade && g.Code != msgtypes.Reading) || !g.Timestamp.IsZero() || len(g.Fields) == 0 {
		return g
	}

	t, err := time.ParseInLocation(formatHRDateOnly, g.Fields[0], now.Location())
	if err != nil {
		return g
	}

	year := now.Year()
	if now.Month() < time.September {
		year--
	}

	if t.Month() < time.September {
		year++
	}

	d := time.Date(year, t.Month(), t.Day(), 0, 0, 0, 0, now.Location())

	// time.Date rolls 29 February into March in a common year.
	if d.Day() == t.Day() {
		g.Timestamp = d
	}

	return g
}
