// SPDX-FileCopyrightText: 2022 Dinko Korunic
// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/hako/durafmt"
	"github.com/peterbourgon/ff/v4"
	"github.com/peterbourgon/ff/v4/ffhelp"
)

const (
	DefaultConfFile        = ".e-dnevnik.toml"     // default configuration filename
	DefaultCalendarToken   = "calendar_token.json" // default Google Calendar token file
	DefaultTickInterval    = 1 * time.Hour         // default (and minimal permitted value) is 1 tick per 1h
	MaxTickInterval        = 365 * 24 * time.Hour  // ceiling: jitter scales the interval by up to 1.1 as a float
	DefaultRelevancePeriod = 720 * time.Hour       // default relevance window for grade/exam events (~30 days)
	DefaultRetries         = 3                     // default retry attempts
	DefaultDBPath          = ".e-dnevnik.db"       // default SQLite DB
	DefaultQuietStart      = 23 * 60               // default start of quiet hours (23:00), in minutes since midnight
	DefaultQuietEnd        = 6 * 60                // default end of quiet hours (06:00), in minutes since midnight
)

var (
	debug, debugEvents, daemon, help, emulation, colorLogs, version, jitter, readingList *bool
	examAlerts, nationalExamAlerts, digestAlerts, driftCheck, absenceAlerts, noteAlerts  *bool
	confFile, dbFile, cpuProfile, memProfile, calTokFile, archiveFile                    *string
	tickInterval, relevancePeriod                                                        *time.Duration
	retries                                                                              *uint
	quietHours                                                                           *quietWindow
)

// parseFlags populates the package-level flag pointers.
func parseFlags() {
	fs := ff.NewFlagSet("e-dnevnik-bot")

	debug = fs.Bool('v', "verbose", "verbose/debug log level")
	debugEvents = fs.Bool('0', "fulldebug", "log every scraped event (only with verbose mode)")
	daemon = fs.Bool('d', "daemon", "enable daemon mode (running as a service)")
	help = fs.Bool('?', "help", "display help")
	emulation = fs.Bool('t', "test", "send a test event (to check if messaging works)")
	colorLogs = fs.Bool('l', "colorlogs", "enable colorized console logs")
	version = fs.BoolLong("version", "display program version")
	readingList = fs.BoolLong("readinglist", "send reading list alerts")
	examAlerts = fs.BoolLongDefault("exams", true, "send exam alerts")
	nationalExamAlerts = fs.BoolLongDefault("nationalexams", true, "send national exam alerts")
	absenceAlerts = fs.BoolLongDefault("absences", false, "send absence alerts")
	noteAlerts = fs.BoolLongDefault("notes", true, "send class teacher note, behaviour and activity alerts")
	digestAlerts = fs.BoolLongDefault("digest", true, "send weekly exam digest (also needs [digest] enabled)")
	driftCheck = fs.BoolLong("driftcheck", "check grades against the portal's own averages and warn when the portal changes")
	jitter = fs.BoolDefault('j', "jitter", true, "enable slight (up to 10%) jitter for tick intervals")

	confFile = fs.String('f', "conffile", DefaultConfFile, "configuration file (in TOML)")
	dbFile = fs.String('b', "database", DefaultDBPath, "alert database file")
	calTokFile = fs.String('g', "calendartoken", DefaultCalendarToken, "Google Calendar token file")
	cpuProfile = fs.String('c', "cpuprofile", "", "CPU profile output file")
	memProfile = fs.String('m', "memprofile", "", "memory profile output file")
	archiveFile = fs.StringLong("archive", "", "keep every scraped event in this SQLite file for your own analysis (off when empty)")

	tickInterval = fs.Duration('i', "interval", DefaultTickInterval, "interval between polls when in daemon mode")
	relevancePeriod = fs.Duration('p', "relevance", DefaultRelevancePeriod, "maximum relevance period for grade and exam events (0 = unlimited)")

	retries = fs.Uint('r', "retries", DefaultRetries, "number of retry attempts on error")

	quietHours = &quietWindow{start: DefaultQuietStart, end: DefaultQuietEnd}
	fs.Value('q', "quiethours", quietHours, "local time window with no polls in daemon mode, or off")

	var err error

	if err = ff.Parse(fs, os.Args[1:]); err != nil {
		// ff reports --help as an error; it exits 0.
		if errors.Is(err, ff.ErrHelp) {
			fmt.Printf("%s\n", ffhelp.Flags(fs))

			os.Exit(0)
		}

		fmt.Printf("%s\n", ffhelp.Flags(fs))
		fmt.Printf("Error: %v\n", err)

		os.Exit(1)
	}

	if *help {
		fmt.Printf("%s\n", ffhelp.Flags(fs))

		os.Exit(0)
	}

	if *version {
		fmt.Printf("e-dnevnik-bot %v %v%v, built on %v, with %v\n", GitTag, GitCommit, GitDirty,
			BuildTime, runtime.Version())

		os.Exit(0)
	}

	// Stays here, not in clampFlags: initLog reads *debug to pick the level.
	if *debugEvents {
		*debug = true
	}
}

// clampFlags applies the guard rails on parsed values, reporting each
// adjustment.
//
// Called after initLog because these are the process's first log lines: run
// during parsing they predate SetGlobalLevel and the console writer, so they
// ignored LOG_LEVEL and printed as raw JSON inside a colourised -l session.
//
// Deferring them costs nothing — every consumer runs later than initLog, the
// earliest being main's daemon banner.
func clampFlags() {
	if *tickInterval < DefaultTickInterval {
		logger.Info().Msgf("Poll interval is below %v, so I will default to %v",
			durafmt.Parse(DefaultTickInterval).String(), durafmt.Parse(DefaultTickInterval).String())

		*tickInterval = DefaultTickInterval
	}

	// Jitter converts up to 1.1 times the interval from float64, and Go leaves
	// an out-of-range conversion undefined: amd64 wraps it negative, and the
	// ticker's Reset panics on the first poll.
	if *tickInterval > MaxTickInterval {
		logger.Info().Msgf("Poll interval is above %v, so I will use %v",
			durafmt.Parse(MaxTickInterval).String(), durafmt.Parse(MaxTickInterval).String())

		*tickInterval = MaxTickInterval
	}

	// Still polls once per window, so a warning: it may be a swapped range.
	if *daemon && quietHours.tooShortFor(*tickInterval) {
		logger.Warn().Msgf("Quiet hours %v leave %v a day to poll, less than the poll interval of %v; expect one poll a day",
			quietHours, durafmt.Parse(quietHours.activeSpan()).String(), durafmt.Parse(*tickInterval).String())
	}

	if *relevancePeriod < 0 {
		logger.Info().Msg("Negative relevance period is not valid, resetting to unlimited (0)")

		*relevancePeriod = 0
	}

	// retry-go reads Attempts(0) as unlimited.
	if *retries == 0 {
		logger.Info().Msg("Retries flag set to 0; clamping to 1 (no retries) — retry-go interprets 0 as unlimited")

		*retries = 1
	}
}
