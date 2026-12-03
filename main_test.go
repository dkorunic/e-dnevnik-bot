// SPDX-FileCopyrightText: 2025 Dinko Korunic
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/config"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/queue"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
)

// TestMain initialises package-level flag pointers that msgDedup and other
// functions dereference. Without this, any test that calls those functions
// would panic with a nil-pointer dereference.
func TestMain(m *testing.M) {
	dbg := false
	debugEvents = &dbg

	rl := false
	readingList = &rl

	on := true
	examAlerts = &on
	nationalExamAlerts = &on
	absenceAlerts = &on
	noteAlerts = &on
	digestAlerts = &on
	driftCheck = &on

	rp := time.Duration(0)
	relevancePeriod = &rp

	archiveFile = new("")

	os.Exit(m.Run())
}

func TestDurationRandJitter(t *testing.T) {
	t.Parallel()
	duration := 100 * time.Second
	min := time.Duration(float64(duration) * 0.9)
	max := time.Duration(float64(duration) * 1.1)

	for range 100 {
		jittered := durationRandJitter(duration)
		if jittered < min || jittered > max {
			t.Errorf("jittered duration %v is outside the expected range [%v, %v]", jittered, min, max)
		}
	}
}

// TestDurationRandJitterAtCeiling: the largest interval clampFlags lets through
// must survive jitter's float round trip. Past int64, amd64 wraps the delay
// negative and ticker.Reset panics, while arm64 saturates, so the bound is
// checked by arithmetic as well as by sampling.
func TestDurationRandJitterAtCeiling(t *testing.T) {
	t.Parallel()

	if float64(MaxTickInterval)*1.1 >= math.MaxInt64 {
		t.Fatalf("MaxTickInterval %v jittered by 1.1 overflows time.Duration", MaxTickInterval)
	}

	for range 100 {
		if d := durationRandJitter(MaxTickInterval); d < MaxTickInterval*9/10 || d > MaxTickInterval*11/10 {
			t.Fatalf("jittered ceiling %v is outside [0.9, 1.1] of %v", d, MaxTickInterval)
		}
	}
}

// openExistingDB is a test helper that creates a DB, seeds one entry so the
// file exists on disk, closes it, and re-opens it. On the second open
// Existing() returns true, simulating a "not first run" scenario.
func openExistingDB(t *testing.T, path string) *sqlitedb.Edb {
	t.Helper()

	eDB, err := sqlitedb.New(context.Background(), path)
	if err != nil {
		t.Fatalf("sqlitedb.New failed: %v", err)
	}

	_, _ = eDB.CheckAndFlagTTL(context.Background(), "seed", "seed", []string{"seed"})
	eDB.Close()

	eDB, err = sqlitedb.New(context.Background(), path)
	if err != nil {
		t.Fatalf("sqlitedb.New (reopen) failed: %v", err)
	}

	return eDB
}

// TestStoreOverflowSpillsToQueue: a fan-out spill (full messenger buffer) must
// land in the target messenger's queue for next-cycle delivery.
func TestStoreOverflowSpillsToQueue(t *testing.T) {
	t.Parallel()

	eDB := openExistingDB(t, t.TempDir()+"/overflow.db")
	defer eDB.Close() //nolint:errcheck

	queueName := []byte("test-overflow-queue")
	g := msgtypes.Message{Code: msgtypes.Exam, Username: "u", Subject: "spilled"}

	storeOverflow(context.Background(), eDB, queueName, g)

	got := queue.FetchFailedMsgs(context.Background(), eDB, queueName)
	if len(got) != 1 || got[0].Msg.Subject != "spilled" {
		t.Fatalf("FetchFailedMsgs = %+v, want the spilled message", got)
	}
}

// TestCheckCalendarCorruptTokenDefers verifies that a present-but-undecodable
// token file defers Calendar (queue-only stub) instead of enabling the live
// messenger, which would otherwise fail every poll cycle at runtime.
// Cannot run in parallel — modifies the package-level calTokFile flag pointer.
func TestCheckCalendarCorruptTokenDefers(t *testing.T) {
	tokFile := filepath.Join(t.TempDir(), "calendar_token.json")
	if err := os.WriteFile(tokFile, []byte("not valid json {"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := calTokFile
	calTokFile = &tokFile

	defer func() { calTokFile = orig }()

	cfg := config.TomlConfig{CalendarEnabled: true}
	checkCalendar(context.Background(), &cfg)

	if cfg.CalendarEnabled {
		t.Error("CalendarEnabled should be false after corrupt-token detection")
	}

	if !cfg.CalendarDeferred {
		t.Error("CalendarDeferred should be true so exams queue until re-auth")
	}
}

// TestMsgDedupYearInferenceFutureMonth verifies Bug 8A from TESTING-PLAN:
// a grade whose DD.MM. date is further ahead than hrDateFutureSlackDays must be
// assigned last year. Swapping the two AddDate branches would assign it the
// current year, making it appear to be a future date and passing the filter.
func TestMsgDedupYearInferenceFutureMonth(t *testing.T) {
	// Cannot run in parallel — modifies package-level flag pointers.
	now := time.Now()

	// Skip from October: adding 3 wraps into January, making year ambiguous.
	if now.Month() >= time.October {
		t.Skip("skipping from October: month-wrap makes year ambiguous")
	}

	// Three months: the first of even two months on can be inside the slack.
	futureMonth := now.Month() + 3
	dateStr := time.Date(0, futureMonth, 1, 0, 0, 0, 0, time.UTC).Format("2.1.")

	// Set relevance period short enough (30 days) to suppress last year's grade.
	rp := 30 * 24 * time.Hour
	relevancePeriod = &rp

	defer func() {
		zero := time.Duration(0)
		relevancePeriod = &zero
	}()

	eDB := openExistingDB(t, t.TempDir()+"/dedup-future.db")
	defer eDB.Close()

	gradesScraped := make(chan msgtypes.Message, 1)
	gradesMsg := make(chan msgtypes.Message, 10)

	gradesScraped <- msgtypes.Message{
		Code:     msgtypes.Grade,
		Username: "testuser",
		Subject:  "Matematika",
		Fields:   []string{dateStr, "5"},
	}
	close(gradesScraped)

	var wg sync.WaitGroup

	msgDedup(context.Background(), eDB, &wg, gradesScraped, gradesMsg, nil, nil)
	wg.Wait()

	// Drain channel so assertion does not depend on buffer capacity.
	var msgs []msgtypes.Message
	for m := range gradesMsg {
		msgs = append(msgs, m)
	}

	// Future month must be inferred as last year and dropped by the relevance filter.
	if len(msgs) > 0 {
		t.Errorf("grade from future month %v should be suppressed as last year's grade (Bug 8A: swapped AddDate branches)", futureMonth)
	}
}

// TestMsgDedupYearInferenceSameDayNotSuppressed verifies Bug 8B from TESTING-PLAN:
// a grade received TODAY (same month and day) must be treated as this year and
// NOT suppressed. The `>=` off-by-one mutation would treat today's grade as
// last year's, causing the relevance filter to suppress a valid alert.
func TestMsgDedupYearInferenceSameDayNotSuppressed(t *testing.T) {
	// Cannot run in parallel — modifies package-level flag pointers.
	now := time.Now()
	todayStr := time.Date(0, now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Format("2.1.")

	// 1-day window: last-year assignment fails, current-year (today) passes.
	rp := 24 * time.Hour
	relevancePeriod = &rp

	defer func() {
		zero := time.Duration(0)
		relevancePeriod = &zero
	}()

	eDB := openExistingDB(t, t.TempDir()+"/dedup-today.db")
	defer eDB.Close()

	gradesScraped := make(chan msgtypes.Message, 1)
	gradesMsg := make(chan msgtypes.Message, 10)

	gradesScraped <- msgtypes.Message{
		Code:     msgtypes.Grade,
		Username: "testuser",
		Subject:  "Fizika",
		Fields:   []string{todayStr, "5"},
	}
	close(gradesScraped)

	var wg sync.WaitGroup

	msgDedup(context.Background(), eDB, &wg, gradesScraped, gradesMsg, nil, nil)
	wg.Wait()

	// msgDedup closes gradesMsg via defer; drain it after Wait.
	var msgs []msgtypes.Message
	for m := range gradesMsg {
		msgs = append(msgs, m)
	}

	if len(msgs) == 0 {
		t.Error("today's grade should NOT be suppressed (Bug 8B: >= instead of > treats today as last year)")
	}
}

// TestStoreOverflowSurvivesCancelledContext: the spill happens after msgDedup
// has already flagged the event, so a write that fails on a cancelled context
// loses the alert for good — the portal never re-offers a flagged event.
// context.WithoutCancel is what stops a mid-cycle SIGTERM becoming a loss.
func TestStoreOverflowSurvivesCancelledContext(t *testing.T) {
	t.Parallel()

	eDB := openExistingDB(t, t.TempDir()+"/overflow-cancelled.db")
	defer eDB.Close() //nolint:errcheck

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	queueName := []byte("test-overflow-cancelled-queue")
	g := msgtypes.Message{Code: msgtypes.Exam, Username: "u", Subject: "spilled-during-shutdown"}

	storeOverflow(ctx, eDB, queueName, g)

	got := queue.FetchFailedMsgs(context.Background(), eDB, queueName)
	if len(got) != 1 || got[0].Msg.Subject != "spilled-during-shutdown" {
		t.Fatalf("FetchFailedMsgs = %+v, want the spill persisted despite a cancelled context; storeOverflow must detach via context.WithoutCancel or the flagged event is lost forever",
			got)
	}
}
