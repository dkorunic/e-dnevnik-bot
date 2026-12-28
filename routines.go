// SPDX-FileCopyrightText: 2022 Dinko Korunic
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	runtimedebug "runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/dkorunic/e-dnevnik-bot/internal/config"
	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/dkorunic/e-dnevnik-bot/internal/messenger"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/queue"
	"github.com/dkorunic/e-dnevnik-bot/internal/scrape"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
	"github.com/tj/go-spin"
)

const (
	messengerBufLen    = 100                    // per-messenger fan-out channel buffer
	spinnerRotateDelay = 100 * time.Millisecond // spinner delay
	githubLatestURL    = "https://api.github.com/repos/dkorunic/e-dnevnik-bot/releases/latest"
	githubMaxBody      = 1 << 20 // far above any release description
	// Bounds the release check so a stalled API can't outlive a poll cycle.
	versionCheckTimeout = 30 * time.Second
)

var (
	ErrScrapingUser = errors.New("error scraping data for User")
	ErrFanOutPanic  = errors.New("message fan-out panicked")
	ErrDedupPanic   = errors.New("message dedup panicked")
	ErrGitHubStatus = errors.New("unexpected GitHub answer")
	ErrDiscord      = errors.New("Discord messenger issue")  //nolint:staticcheck
	ErrTelegram     = errors.New("Telegram messenger issue") //nolint:staticcheck
	ErrSlack        = errors.New("Slack messenger issue")    //nolint:staticcheck
	ErrMail         = errors.New("Mail messenger issue")     //nolint:staticcheck
	ErrCalendar     = errors.New("Google Calendar issue")    //nolint:staticcheck
	ErrCalDAV       = errors.New("CalDAV issue")
	ErrWhatsApp     = errors.New("WhatsApp issue")
	ErrWebhook      = errors.New("webhook issue")

	// Parses the portal's "D.M." grade date column. Do not normalise —
	// values like "15.4." would stop parsing.
	formatHRDateOnly = "2.1."
)

// maxDedupDBErrors is how many consecutive database errors dedup absorbs
// before it stops flagging for the cycle.
const maxDedupDBErrors = 3

// dedupFailures absorbs CheckAndFlagOutbox errors for one dedup run. A failed
// event stays unflagged, so it re-scrapes next cycle, and its user counts as
// failed: no seed marker or digest claim may settle on a view missing it. A
// transient lock (busy_timeout under queue writes) used to stop the daemon.
type dedupFailures struct {
	sr *seedRun
	dg *digestRun
	n  int // consecutive errors
}

func (f *dedupFailures) markFailed(u string) {
	if f.sr != nil {
		f.sr.failed.add(u)
	}

	if f.dg != nil {
		f.dg.failed.add(u)
	}
}

// record logs err for user's event and reports whether to stop flagging this
// cycle: past maxDedupDBErrors in a row each further event would wait out
// busy_timeout, so every user is then marked failed.
func (f *dedupFailures) record(user string, err error) bool {
	logger.Error().Msgf("Unable to record event for user %v, retrying it next cycle: %v", user, err)
	exitWithError.Store(true)
	f.markFailed(user)

	f.n++
	if f.n < maxDedupDBErrors {
		return false
	}

	logger.Error().Msg("Database keeps failing, skipping the rest of this cycle")

	var users []string

	switch {
	case f.sr != nil:
		users = f.sr.users
	case f.dg != nil:
		users = f.dg.users
	}

	for _, u := range users {
		f.markFailed(u)
	}

	return true
}

// scrapeStage is a test seam: runPollCycle's teardown ordering is observable
// only with events in flight, which otherwise needs the live portal.
var scrapeStage = scrapers

// scrapeUser is a test seam: a scrape's outcome otherwise needs the live portal.
var scrapeUser = scrape.GetGradesAndEvents

// scrapers scrapes every configured user, recording failed scrapes in failed.
func scrapers(ctx context.Context, wgScrape *sync.WaitGroup, gradesScraped chan<- msgtypes.Message, cfg config.TomlConfig, failed *userSet) {
	logger.Debug().Msg("Starting scrapers")

	for _, i := range cfg.User {
		wgScrape.Go(func() {
			// A bug that one account's pages trip must not stop the others.
			defer func() {
				if r := recover(); r != nil {
					logger.Error().Msgf("%v %v: scraper panicked: %v", ErrScrapingUser, i.Username, r)
					logger.Debug().Msgf("%s", runtimedebug.Stack())
					failed.add(i.Username)
					exitWithError.Store(true)
				}
			}()

			err := scrapeUser(ctx, gradesScraped, i.Username, i.Password, *retries)

			// Complete, so not a failure: only those codes' seed markers wait.
			se, partial := errors.AsType[*scrape.SkippedError](err)
			if partial {
				failed.addSkipped(i.Username, se.Codes)
			}

			// Complete, so not a failure: sendDriftAlerts decides what it means.
			if de, ok := errors.AsType[*scrape.DriftError](err); ok {
				if !*driftCheck {
					logger.Debug().Msgf("Portal drift for user %v ignored (no --driftcheck): %v", i.Username, de)

					return
				}

				logger.Warn().Msgf("Portal drift for user %v: %v", i.Username, de)
				failed.addDrift(i.Username, de.Findings)

				return
			}

			if partial {
				return
			}

			if err != nil {
				// A failed scrape must not read as a quiet week.
				failed.add(i.Username)

				// Normal over the summer break, and parseClasses has warned.
				if errors.Is(err, scrape.ErrNoActiveClasses) {
					logger.Debug().Msgf("Nothing to scrape for user %v: %v", i.Username, err)

					return
				}

				// A shutdown is not a cycle failure.
				if ctx.Err() != nil && errors.Is(err, context.Canceled) {
					logger.Debug().Msgf("Scraping aborted by shutdown for user %v", i.Username)

					return
				}

				logger.Warn().Msgf("%v %v: %v", ErrScrapingUser, i.Username, err)
				exitWithError.Store(true)
			}
		})
	}
}

// flagMessengerError latches the run as failed, except on shutdown
// cancellation — a clean SIGTERM must not exit non-zero.
func flagMessengerError(ctx context.Context, sentinel, err error) {
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		logger.Debug().Msgf("Messenger aborted by shutdown: %v", err)

		return
	}

	logger.Warn().Msgf("%v: %v", sentinel, err)
	exitWithError.Store(true)
}

// msgSend fans gradesMsg out to every enabled messenger, one buffered channel
// and goroutine each. Delivery is non-blocking; see dispatch.
//
// The deferred close must precede wgInner.Wait(): a drain loop exits only once
// its channel closes, so the reverse order deadlocks.
func msgSend(ctx context.Context, eDB *sqlitedb.Edb, wgMsg *sync.WaitGroup, gradesMsg <-chan msgtypes.Message, cfg config.TomlConfig) {
	wgMsg.Go(func() {
		var wgInner sync.WaitGroup

		var sinks []messengerSink

		// Registers a sink and drains it in a tracked goroutine.
		start := func(queueName []byte, run func(ch <-chan msgtypes.Message)) {
			ch := make(chan msgtypes.Message, messengerBufLen)
			sinks = append(sinks, messengerSink{ch: ch, queue: queueName})

			wgInner.Add(1)

			wgMsg.Go(func() {
				defer wgInner.Done()

				run(ch)
			})
		}

		// Close before wait — see doc comment.
		defer func() {
			for _, s := range sinks {
				close(s.ch)
			}

			wgInner.Wait()
		}()

		// The message being dispatched and the index of the sink it was
		// headed for; sinks before it already hold it (cf. recoverDedup's
		// flagged).
		var (
			inflight *msgtypes.Message
			reached  int
		)

		// LIFO: runs before the close/wait defer, so the drain finishes while
		// this stage still owns gradesMsg.
		defer func() {
			if r := recover(); r != nil {
				recoverFanOut(ctx, eDB, sinks, gradesMsg, inflight, reached, r)
			}
		}()

		if cfg.DiscordEnabled {
			start(messenger.DiscordQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.Discord(ctx, eDB, ch, messenger.DiscordConfig{
					Token:   cfg.Discord.Token,
					UserIDs: cfg.Discord.UserIDs,
					Retries: *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrDiscord, err)
				}
			})
		}

		if cfg.TelegramEnabled {
			start(messenger.TelegramQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.Telegram(ctx, eDB, ch, messenger.TelegramConfig{
					Token:   cfg.Telegram.Token,
					ChatIDs: cfg.Telegram.ChatIDs,
					Retries: *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrTelegram, err)
				}
			})
		}

		if cfg.SlackEnabled {
			start(messenger.SlackQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.Slack(ctx, eDB, ch, messenger.SlackConfig{
					Token:   cfg.Slack.Token,
					ChatIDs: cfg.Slack.ChatIDs,
					Retries: *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrSlack, err)
				}
			})
		}

		if cfg.MailEnabled {
			start(messenger.MailQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.Mail(ctx, eDB, ch, messenger.MailConfig{
					Server:   cfg.Mail.Server,
					Port:     cfg.Mail.Port,
					Username: cfg.Mail.Username,
					Password: cfg.Mail.Password,
					From:     cfg.Mail.From,
					Subject:  cfg.Mail.Subject,
					Subjects: cfg.Mail.SubjectByCode,
					To:       cfg.Mail.To,
					Retries:  *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrMail, err)
				}
			})
		}

		if cfg.CalendarEnabled {
			start(messenger.CalendarQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.Calendar(ctx, eDB, ch, messenger.CalendarConfig{
					Name:    cfg.Calendar.Name,
					TokFile: *calTokFile,
					Retries: *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrCalendar, err)
				}
			})
		}

		// Calendar configured but not yet initializable: queue-only stub
		// preserves exams. Mutually exclusive with CalendarEnabled.
		if cfg.CalendarDeferred {
			start(messenger.CalendarQueueName, func(ch <-chan msgtypes.Message) {
				messenger.CalendarDeferred(ctx, eDB, ch)
			})
		}

		if cfg.CalDAVEnabled {
			start(messenger.CalDAVQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.CalDAV(ctx, eDB, ch, messenger.CalDAVConfig{
					URL:      cfg.CalDAV.URL,
					Username: cfg.CalDAV.Username,
					Password: cfg.CalDAV.Password,
					Retries:  *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrCalDAV, err)
				}
			})
		}

		if cfg.WhatsAppEnabled {
			start(messenger.WhatsAppQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.WhatsApp(ctx, eDB, ch, messenger.WhatsAppConfig{
					UserIDs: cfg.WhatsApp.UserIDs,
					Groups:  cfg.WhatsApp.Groups,
					Retries: *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrWhatsApp, err)
				}
			})
		}

		if cfg.WebhookEnabled {
			start(messenger.WebhookQueueName, func(ch <-chan msgtypes.Message) {
				if err := messenger.Webhook(ctx, eDB, ch, messenger.WebhookConfig{
					Hooks:   cfg.Webhook,
					Retries: *retries,
				}); err != nil {
					flagMessengerError(ctx, ErrWebhook, err)
				}
			})
		}

		// Ends when gradesMsg closes.
		for g := range gradesMsg {
			inflight = &g

			for i, s := range sinks {
				reached = i
				dispatchFn(ctx, eDB, s, g)
			}

			inflight = nil
		}
	})
}

// holdAlerts stands in for msgSend in a held cycle. Each message already has its
// outbox row, so reading gradesMsg is all that is left to do.
func holdAlerts(wgMsg *sync.WaitGroup, gradesMsg <-chan msgtypes.Message) {
	wgMsg.Go(func() {
		held := 0
		for range gradesMsg {
			held++
		}

		if held > 0 {
			logger.Info().Msgf("Quiet hours: holding %d alerts for the next poll", held)
		}
	})
}

// recoverFanOut costs the cycle instead of the process, mirroring
// recoverMessenger.
//
// The drain is mandatory: msgDedup's handoff is a blocking send, so a fan-out
// that stops reading wedges it and runPollCycle never returns — a silent hang
// in place of a visible crash. Drained messages are already dedup-flagged and
// will never be re-scraped, so they go to the queues.
//
// inflight is equally flagged, and sinks[:reached] already have it. The sink
// that panicked is included in the spill: dispatch only panics while spilling,
// so it may hold the message already, and a duplicate beats a loss.
func recoverFanOut(ctx context.Context, eDB *sqlitedb.Edb, sinks []messengerSink, gradesMsg <-chan msgtypes.Message,
	inflight *msgtypes.Message, reached int, r any,
) {
	logger.Error().Msgf("%v, spilling undelivered messages to the queues: %v", ErrFanOutPanic, r)
	exitWithError.Store(true)

	spilled := 0

	if inflight != nil {
		spillAll(ctx, eDB, sinks[reached:], *inflight)

		spilled++
	}

	for g := range gradesMsg {
		spillAll(ctx, eDB, sinks, g)

		spilled++
	}

	if spilled > 0 {
		logger.Warn().Msgf("Spilled %v messages to the messenger queues after the fan-out failed", spilled)
	}
}

// spillAll queues g for every messenger, containing its own panic so a failing
// store cannot abort the caller's drain. Losing one message beats losing every
// later one to a deadlock.
func spillAll(ctx context.Context, eDB *sqlitedb.Edb, sinks []messengerSink, g msgtypes.Message) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error().Msgf("%v: dropping a message while spilling: %v", ErrFanOutPanic, r)
		}
	}()

	for _, s := range sinks {
		spill(ctx, eDB, s, g)
	}
}

// messengerSink is a messenger's fan-out channel plus the queue for spills.
type messengerSink struct {
	ch    chan msgtypes.Message
	queue []byte
}

// dispatch delivers g to one messenger without ever blocking the fan-out. A
// full buffer means that messenger is behind (mail mid-retry, say), so the
// message spills to its queue rather than pacing every other messenger.
// Trade-off: it arrives a cycle late and slightly out of order.
func dispatch(ctx context.Context, eDB *sqlitedb.Edb, s messengerSink, g msgtypes.Message) {
	select {
	case s.ch <- g:
	default:
		spill(ctx, eDB, s, g)
	}
}

// dispatchFn is a test seam (cf. scrapeStage): a fan-out panic is reachable
// only through dispatch, and forcing one otherwise means racing a failing
// backend to fill its buffer.
var dispatchFn = dispatch

// spill queues g for one messenger, to deliver next cycle.
func spill(ctx context.Context, eDB *sqlitedb.Edb, s messengerSink, g msgtypes.Message) {
	// A row this messenger would discard is one nothing can consume.
	if !messenger.QueueAccepts(s.queue, g) {
		return
	}

	storeOverflow(ctx, eDB, s.queue, g)
}

// storeOverflow spills g to a messenger's queue when its channel is full,
// detached from ctx so a spill during shutdown still lands. A store failure
// only logs — the event is already dedup-flagged, so there is no fallback.
func storeOverflow(ctx context.Context, eDB *sqlitedb.Edb, queueName []byte, g msgtypes.Message) {
	if err := queue.StoreFailedMsgs(ctx, eDB, queueName, g); err != nil {
		logger.Error().Msgf("%v: %v", queue.ErrQueueing, err)
	}
}

// enabledQueues lists the queues of the messengers msgSend will start. Keep the
// two in step: a messenger missing here loses only what a hard kill interrupts.
func enabledQueues(cfg config.TomlConfig) [][]byte {
	var names [][]byte

	for _, q := range []struct {
		name    []byte
		enabled bool
	}{
		{messenger.DiscordQueueName, cfg.DiscordEnabled},
		{messenger.TelegramQueueName, cfg.TelegramEnabled},
		{messenger.SlackQueueName, cfg.SlackEnabled},
		{messenger.MailQueueName, cfg.MailEnabled},
		{messenger.CalendarQueueName, cfg.CalendarEnabled || cfg.CalendarDeferred},
		{messenger.CalDAVQueueName, cfg.CalDAVEnabled},
		{messenger.WhatsAppQueueName, cfg.WhatsAppEnabled},
		{messenger.WebhookQueueName, cfg.WebhookEnabled},
	} {
		if q.enabled {
			names = append(names, q.name)
		}
	}

	return names
}

// recoverOutbox hands what a killed or held cycle left in the outbox to every
// messenger's queue, for this cycle's resend. Nothing says which messengers
// already delivered a row, so after a hard kill those send it again: a duplicate
// instead of a loss. A row stays until every queue holds it.
func recoverOutbox(ctx context.Context, eDB *sqlitedb.Edb, cfg config.TomlConfig) {
	rows := queue.FetchOutbox(ctx, eDB)
	if len(rows) > 0 {
		logger.Info().Msgf("Queueing %d messages left by the previous cycle; after a hard kill some may repeat", len(rows))
	}

	for _, q := range rows {
		stored := true

		for _, name := range enabledQueues(cfg) {
			if !messenger.QueueAccepts(name, q.Msg) {
				continue
			}

			if err := queue.StoreFailedMsgs(ctx, eDB, name, q.Msg); err != nil {
				logger.Error().Msgf("%v: %v", queue.ErrQueueing, err)

				stored = false
			}
		}

		if stored {
			queue.Dequeue(ctx, eDB, q.Key)
		}
	}
}

// msgDedup forwards only events the dedup store has not seen before, and only
// once past a user's first run — their existing events seed silently instead
// of flooding. With sr set the first run is tracked per user (see seedRun);
// nil falls back to the whole database being fresh or not.
//
// With dg set, it also emits due weekly digests once scraping ends.
func msgDedup(ctx context.Context, eDB *sqlitedb.Edb, wgFilter *sync.WaitGroup, gradesScraped <-chan msgtypes.Message, gradesMsg chan<- msgtypes.Message,
	dg *digestRun, sr *seedRun,
) {
	wgFilter.Go(func() {
		// Close gradesMsg on exit so msgSend's fan-out loop unblocks.
		defer close(gradesMsg)

		// Marked seen but not yet handed over. Dedup never re-fires a flagged
		// event, so a panic in that window must forward it (cf.
		// recoverMessenger's inflight).
		var flagged *msgtypes.Message

		// LIFO: runs before the close, while gradesScraped is still owned and
		// gradesMsg still open.
		defer func() {
			if r := recover(); r != nil {
				recoverDedup(gradesScraped, gradesMsg, flagged, r)
			}
		}()

		// firstRun reports whether user's events of code this cycle only seed.
		firstRun := func(string, msgtypes.EventCode) bool { return !eDB.Existing() }

		var seeded, codeSeeded map[string]bool

		if sr != nil {
			var ok bool

			seeded, ok = loadSeeded(ctx, eDB, sr)
			if !ok {
				// Flag nothing, digest claims included: see loadSeeded. The
				// drain is what lets the scrapers finish (cf. recoverDedup). A
				// shutdown cutting the read short is no failure.
				if ctx.Err() == nil {
					logger.Error().Msg("Unable to record first-run state in a new database, skipping this cycle")
					exitWithError.Store(true)
				}

				for range gradesScraped {
				}

				return
			}

			codeSeeded = loadCodeSeeded(ctx, eDB)

			firstRun = func(user string, code msgtypes.EventCode) bool {
				return isFirstRun(seeded, codeSeeded, user, code)
			}
		} else if !eDB.Existing() {
			logger.Info().Msg("Newly initialized database, won't send new-event alerts in this run")
		}

		now := time.Now()

		dbFail := dedupFailures{sr: sr, dg: dg}

		// Every scraped event, whatever dedup decides: see archiveEvents.
		var archived []msgtypes.Message

		var exams map[string][]msgtypes.Message
		if dg != nil {
			exams = make(map[string][]msgtypes.Message, len(dg.users))
		}

		for g := range gradesScraped {
			// Previous iteration reached a decision.
			flagged = nil

			// Bail before flagging: unflagged events re-scrape next run; flagged ones can't drop.
			if ctx.Err() != nil {
				return
			}

			if *debugEvents {
				logger.Debug().Msgf("Received event for: %v/%v: %+v", g.Username, g.Subject, g)
			}

			if sr != nil && sr.archive != "" {
				archived = append(archived, g)
			}

			// Before dedup: the digest also lists already-announced exams.
			if exams != nil && g.Code == msgtypes.Exam {
				exams[g.Username] = append(exams[g.Username], g)
			}

			forward := false

			// Identity first: the average row is display only (see withAverage).
			key := g.Fields
			aliases := classAliases(g)
			g = withAverage(g)

			// Seeded regardless of forward (not skipped before the flag), which
			// prevents a flood when a suppressing flag is first enabled.
			found, err := eDB.CheckAndFlagOutbox(ctx, g.Username, g.Subject, key, func() ([]byte, []byte, error) {
				forward = !firstRun(g.Username, g.Code) && !suppressedCode(g.Code) && !isStaleEvent(g, now)
				if !forward {
					return nil, nil, nil
				}

				return queue.OutboxRow(g)
			}, aliases...)
			if err != nil {
				// The guard above cannot cover the wait for the database. Judged by
				// ctx, not the error, which is the driver's to word: any error leaves
				// the event unflagged, so it re-scrapes next run either way.
				if ctx.Err() != nil {
					return
				}

				if dbFail.record(g.Username, err) {
					// The drain is what lets the scrapers finish (cf. recoverDedup).
					for range gradesScraped {
					}
				}

				continue
			}

			dbFail.n = 0

			// Flagged: every path from here forwards or deliberately
			// suppresses, so a panic in between must forward.
			flagged = &g

			// Skip a duplicate, a first run (no first-install flood), a suppressed
			// code or a stale event.
			if found || !forward {
				continue
			}

			logger.Info().Msgf("New alert for: %v/%v (code %v)", g.Username, g.Subject, g.Code)

			// Blocking handoff: flagged events must reach msgSend; receiver lives until close.
			gradesMsg <- g

			flagged = nil
		}

		// The last event's decision is made; a digest panic must not forward it.
		flagged = nil

		if sr != nil {
			markSeeded(ctx, eDB, sr, seeded, codeSeeded)
		}

		if dg != nil {
			sendDigestsFn(ctx, eDB, dg, exams, gradesMsg)
		}

		// Off, it neither reads nor writes state. A row left from before still
		// counts on re-enabling, so a stale first sighting can confirm at once.
		if sr != nil && *driftCheck {
			sendDriftAlerts(ctx, eDB, sr, gradesMsg, time.Now())
		}

		// Last: an optional mirror must not delay or, by panicking, cost the
		// digest or a drift alert.
		if sr != nil {
			archiveEvents(ctx, sr, archived)
		}
	})
}

// classAliases returns g's identity under the other class-suffix form. Subject
// carries " / <class>" only while a user has several active classes, so without
// this, gaining or finishing a class would re-alert the user's history.
func classAliases(g msgtypes.Message) []sqlitedb.Alias {
	if g.Class == "" {
		return nil
	}

	suffix := " / " + g.Class

	subject, hadSuffix := strings.CutSuffix(g.Subject, suffix)
	if !hadSuffix {
		subject = g.Subject + suffix
	}

	fields := g.Fields

	// An exam repeats its subject as the first field.
	if g.Code == msgtypes.Exam && len(fields) > 0 && fields[0] == g.Subject {
		fields = slices.Clone(fields)
		fields[0] = subject
	}

	return []sqlitedb.Alias{{SubBucket: subject, Target: fields}}
}

// averageDescription heads the subject-average row of a grade alert.
const averageDescription = "Prosjek"

// withAverage appends the subject average as a last description/value pair, on
// fresh slices: the scraper shares one Descriptions slice per subject. Callers
// take the dedup key first — the average moves with every grade, so hashing it
// would re-alert the whole subject.
func withAverage(g msgtypes.Message) msgtypes.Message {
	if g.Average == "" {
		return g
	}

	g.Descriptions = slices.Concat(g.Descriptions, []string{averageDescription})
	g.Fields = slices.Concat(g.Fields, []string{g.Average})

	return g
}

// suppressedCode reports whether the CLI flags turn off alerts for code.
func suppressedCode(code msgtypes.EventCode) bool {
	switch code {
	case msgtypes.Reading:
		return !*readingList
	case msgtypes.Exam:
		return !*examAlerts
	case msgtypes.NationalExam:
		return !*nationalExamAlerts
	case msgtypes.Absence:
		return !*absenceAlerts
	case msgtypes.Note:
		return !*noteAlerts
	case msgtypes.Grade, msgtypes.FinalGrade, msgtypes.ExamDigest, msgtypes.PortalDrift:
	}

	return false
}

// recoverDedup costs the cycle instead of the process. The asymmetry between
// its two halves is the point:
//
//   - flagged is already committed as seen and can never re-fire, so dropping
//     it loses that alert permanently. It is forwarded; the blocking send is
//     safe because msgSend runs until gradesMsg closes, which happens after.
//   - The gradesScraped backlog never reached CheckAndFlagTTL, so it is
//     unflagged and discarded for the next cycle to re-scrape.
//
// The drain is mandatory either way: the scrapers' send yields only to
// ctx.Done(), which a panic never triggers, so a stage that stops reading
// parks them on a full channel and wgScrape.Wait() never returns.
func recoverDedup(gradesScraped <-chan msgtypes.Message, gradesMsg chan<- msgtypes.Message, flagged *msgtypes.Message, r any) {
	logger.Error().Msgf("%v: %v", ErrDedupPanic, r)
	exitWithError.Store(true)

	// Already seen: forward it or lose it.
	if flagged != nil {
		logger.Warn().Msgf("Forwarding the already-flagged event interrupted by the failure: %v/%v",
			flagged.Username, flagged.Subject)

		gradesMsg <- *flagged
	}

	discarded := 0
	for range gradesScraped {
		discarded++
	}

	if discarded > 0 {
		logger.Warn().Msgf("Discarded %v unflagged events after the dedup stage failed; they will be re-scraped next cycle",
			discarded)
	}
}

// maxLeapYearLookback bounds resolveHRYear's walk. 29 February is the only
// parseable date some years lack, and it does not recur every four — a non-leap
// century (1900, 2100) stretches the worst case to nine steps: from next year
// back to 2096, seen early in 2104.
const maxLeapYearLookback = 9

// hrDateFutureSlackDays is how far ahead of today a "D.M." date may sit and
// still count as this year. A clock without TZ runs in UTC, up to two hours
// behind the portal's Croatian dates, and a teacher may date a grade ahead or
// mistype its month by one. Without slack such a date resolves to last year,
// reads as a year old and is suppressed — after dedup has flagged it, so it
// never alerts. Accepted cost: a real grade from last year this close to its
// anniversary passes the relevance filter, should it ever come up as new.
const hrDateFutureSlackDays = 31

// resolveHRYear dates a "D.M." column to the latest year in which it has
// already passed, or falls within hrDateFutureSlackDays of today. The walk
// exists for 29 February: time.Date rolls it to 1 March in a common year,
// making an older leap-year grade read as days old.
//
// Reports false when no year in range holds the date; callers must fail open.
// Returning a normalised date instead would read as years old and suppress the
// alert silently.
func resolveHRYear(t, now time.Time) (time.Time, bool) {
	limit := time.Date(now.Year(), now.Month(), now.Day()+hrDateFutureSlackDays, 0, 0, 0, 0, t.Location())

	// From next year: 1 January seen on 31 December is within the slack.
	year := now.Year() + 1

	for range maxLeapYearLookback + 1 {
		// Normalisation is what signals the date is absent.
		d := time.Date(year, t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
		if d.Day() == t.Day() && !d.After(limit) {
			return d, true
		}

		year--
	}

	return time.Time{}, false
}

// isStaleEvent reports whether g should be suppressed as too old. Only Exam and
// Grade are time-filtered; every other code, and a zero relevancePeriod, counts
// as fresh. An unparseable date fails open — a stale alert beats a silent drop.
// Logging lives here so the caller stays a flat guard.
func isStaleEvent(g msgtypes.Message, now time.Time) bool {
	if *relevancePeriod <= 0 {
		return false
	}

	switch {
	case g.Code == msgtypes.Exam && !g.Timestamp.IsZero():
		if now.Sub(g.Timestamp) > *relevancePeriod {
			logger.Warn().Msgf("Ignoring old exam event: %v/%v", g.Username, g.Subject)

			return true
		}
	case g.Code == msgtypes.Grade && len(g.Fields) > 0:
		// XXX Fields[0] is assumed to be the grade date. cellValues pads empty
		// cells, so a blank is alignment rather than drift — hence Debug, or a
		// subject with a blank first column logs forever.
		if g.Fields[0] == "" {
			logger.Debug().Msgf("No date to judge relevance for: %v/%v", g.Username, g.Subject)

			return false
		}

		t, err := time.Parse(formatHRDateOnly, g.Fields[0])
		if err != nil {
			// Fail open: a stale alert beats a silent drop.
			logger.Error().Msgf("Unable to parse date for: %v/%v: %v", g.Username, g.Subject, err)

			return false
		}

		resolved, ok := resolveHRYear(t, now)
		if !ok {
			// Fail open: a stale alert beats a silent drop.
			logger.Error().Msgf("Unable to place %q in a year for: %v/%v", g.Fields[0], g.Username, g.Subject)

			return false
		}

		if now.Sub(resolved) > *relevancePeriod {
			logger.Warn().Msgf("Ignoring changes in an old event: %v/%v", g.Username, g.Subject)

			return true
		}
	}

	return false
}

// spinner runs until done is closed, on stderr so JSON logs on stdout stay
// parseable.
func spinner(done <-chan struct{}) {
	s := spin.New()

	for {
		fmt.Fprintf(os.Stderr, "\rWaiting... %v", s.Next())

		// Cancellable so shutdown isn't held by an in-flight sleep.
		select {
		case <-done:
			fmt.Fprint(os.Stderr, "\r")

			return
		case <-time.After(spinnerRotateDelay):
		}
	}
}

// versionCheck notes a newer GitHub release, skipping local and dirty builds.
// Bounded by versionCheckTimeout.
func versionCheck(ctx context.Context, wgVersion *sync.WaitGroup) {
	wgVersion.Go(func() {
		// Local build: the user owns their own version.
		if GitTag == "" || GitDirty != "" {
			return
		}

		currentTag, err := semver.NewVersion(strings.TrimPrefix(GitTag, "v"))
		if err != nil || currentTag == nil {
			logger.Error().Msgf("Unable to parse current version of e-dnevnik-bot: %v", err)

			return
		}

		// A stalled API must not outlive the poll cycle.
		vctx, cancel := context.WithTimeout(ctx, versionCheckTimeout)
		defer cancel()

		tagName, err := latestReleaseTag(vctx)
		if err != nil {
			// Shutdown cancelling mid-request is not an app error.
			if ctx.Err() == nil {
				logger.Error().Msgf("Unable to check for latest release of e-dnevnik-bot: %v", err)
			}

			return
		}

		if tagName == "" {
			logger.Error().Msg("Unable to parse latest release of e-dnevnik-bot: empty TagName")

			return
		}

		latestTag, err := semver.NewVersion(strings.TrimPrefix(tagName, "v"))
		if err != nil || latestTag == nil {
			logger.Error().Msgf("Unable to parse latest release of e-dnevnik-bot: %v", err)

			return
		}

		if latestTag.Compare(currentTag) == 1 {
			logger.Info().Msgf("Newer version of e-dnevnik-bot is available: %v (you are on %v)", latestTag, currentTag)
		}
	})
}

// latestReleaseTag asks GitHub for the newest release, authenticating with
// GITHUB_TOKEN when set.
func latestReleaseTag(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubLatestURL, nil)
	if err != nil {
		return "", err
	}

	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: %v", ErrGitHubStatus, resp.Status)
	}

	var release struct {
		TagName string `json:"tag_name"` //nolint:tagliatelle // GitHub's name
	}

	err = json.NewDecoder(io.LimitReader(resp.Body, githubMaxBody)).Decode(&release)

	return release.TagName, err
}
