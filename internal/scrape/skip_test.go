// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package scrape

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
)

// setCheckDrift flips the package switch for one test. Not parallel-safe, so
// callers must not use t.Parallel.
func setCheckDrift(t *testing.T, on bool) {
	t.Helper()

	orig := CheckDrift
	CheckDrift = on

	t.Cleanup(func() { CheckDrift = orig })
}

// TestPageSkipsAbsorbsAPageFailure: a failed optional page skips its code for
// the cycle, recorded once however many classes fail it, and does not fail the
// scrape.
func TestPageSkipsAbsorbsAPageFailure(t *testing.T) {
	setCheckDrift(t, false)

	var p pageSkips

	if err := p.skip(t.Context(), "u", msgtypes.Absence, nil); err != nil {
		t.Fatalf("skip(nil) = %v", err)
	}

	if len(p.codes) != 0 {
		t.Fatalf("a successful page recorded %v", p.codes)
	}

	for range 2 {
		if err := p.skip(t.Context(), "u", msgtypes.Absence, ErrPageUnreadable); err != nil {
			t.Fatalf("skip() = %v, want the failure absorbed", err)
		}
	}

	if err := p.skip(t.Context(), "u", msgtypes.Note, ErrPageUnreadable); err != nil {
		t.Fatalf("skip() = %v", err)
	}

	if want := []msgtypes.EventCode{msgtypes.Absence, msgtypes.Note}; !slices.Equal(p.codes, want) {
		t.Errorf("codes = %v, want %v", p.codes, want)
	}

	if d := p.flushDrift(); len(d) != 0 {
		t.Errorf("drift = %v without CheckDrift, want none", d)
	}
}

// TestPageSkipsReportsDriftOnlyWhenChecking: with --driftcheck a skipped page is
// a finding, handed over once.
func TestPageSkipsReportsDriftOnlyWhenChecking(t *testing.T) {
	setCheckDrift(t, true)

	var p pageSkips

	if err := p.skip(t.Context(), "u", msgtypes.Note, ErrPageUnreadable); err != nil {
		t.Fatalf("skip() = %v", err)
	}

	if d := p.flushDrift(); len(d) != 1 || !strings.Contains(d[0], ErrPageUnreadable.Error()) {
		t.Errorf("first flush = %v, want the page error", d)
	}

	if d := p.flushDrift(); len(d) != 0 {
		t.Errorf("second flush = %v, want nothing left", d)
	}
}

// TestPageSkipsPassesShutdownThrough: once the scrape itself is over, the error
// must end it, not read as a skipped page of a complete scrape.
func TestPageSkipsPassesShutdownThrough(t *testing.T) {
	setCheckDrift(t, false)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var p pageSkips

	if err := p.skip(ctx, "u", msgtypes.Absence, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("skip() = %v, want context.Canceled", err)
	}

	if len(p.codes) != 0 {
		t.Errorf("codes = %v after shutdown, want none", p.codes)
	}
}

// TestScrapeResultErrorsNameTheirContent: both reach the log, so they must say
// what was skipped or drifted.
func TestScrapeResultErrorsNameTheirContent(t *testing.T) {
	t.Parallel()

	if got := (&DriftError{Findings: []string{"a", "b"}}).Error(); got != "portal HTML drift: a; b" {
		t.Errorf("DriftError = %q", got)
	}

	if got := (&SkippedError{Codes: []msgtypes.EventCode{msgtypes.Note}}).Error(); !strings.HasPrefix(got, "skipped event codes [") {
		t.Errorf("SkippedError = %q", got)
	}

	// scrapers finds both inside the scrape's joined error.
	err := errors.Join(&DriftError{Findings: []string{"a"}}, &SkippedError{Codes: []msgtypes.EventCode{msgtypes.Note}})

	if _, ok := errors.AsType[*DriftError](err); !ok {
		t.Error("DriftError not found in the joined error")
	}

	if _, ok := errors.AsType[*SkippedError](err); !ok {
		t.Error("SkippedError not found in the joined error")
	}
}
