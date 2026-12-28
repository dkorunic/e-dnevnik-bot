// SPDX-FileCopyrightText: 2025 Dinko Korunic
// SPDX-License-Identifier: MIT

package messenger

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/dkorunic/e-dnevnik-bot/internal/config"
	"github.com/dkorunic/e-dnevnik-bot/internal/format"
	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
	"github.com/dkorunic/e-dnevnik-bot/internal/version"
	"github.com/hako/durafmt"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.uber.org/ratelimit"
	_ "modernc.org/sqlite" // register pure-Go sqlite database/sql driver
)

// ContextKey keeps context keys from colliding.
type ContextKey string

const (
	WhatsAppDBName                  = ".e-dnevnik.wa.sqlite"
	WhatsAppDBConnstring            = "file:%v?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(10000)&_txlock=immediate"
	WhatsAppDisplayName             = "Chrome (Linux)"
	WhatsAppOS                      = "Linux"
	WhatsAppAPILimit                = 10 // 10 req/min per user/IP
	WhatsAppWindow                  = 1 * time.Minute
	WhatsAppMinDelay                = WhatsAppWindow / WhatsAppAPILimit
	WhatsAppQueue                   = "whatsapp-queue"
	ConfFileKey          ContextKey = "confFile"

	// Bounds each SendPresence so a stalled socket can't block the callback.
	whatsAppPresenceTimeout = 5 * time.Second

	// How long resolved group JIDs are trusted. Re-resolving is what stops a
	// lost membership from stranding sends on a dead group, which would churn
	// the queue until MaxQueueAge.
	whatsAppGroupsCacheTTL = 24 * time.Hour

	// How long a resolution outlives lookups that match nothing. Long enough
	// to ride out an empty list after a reconnect, short enough that a group
	// the bot has left stops receiving sends.
	whatsAppGroupsStaleLimit = 2 * whatsAppGroupsCacheTTL

	// Bounds the wait for login at the start of a cycle.
	whatsAppLoginTimeout = 30 * time.Second
)

// SendPresenceBounded updates presence best-effort under its own timeout, so a
// stalled socket cannot block the caller. Errors are unrecoverable, so dropped.
func SendPresenceBounded(cli *whatsmeow.Client, p types.Presence) {
	ctx, cancel := context.WithTimeout(context.Background(), whatsAppPresenceTimeout)
	defer cancel()

	_ = cli.SendPresence(ctx, p)
}

var (
	ErrWhatsAppEmptyUserIDs   = errors.New("empty list of WhatsApp UserIDs (JIDs)")
	ErrWhatsAppUnableConnect  = errors.New("unable to connect to WhatsApp database")
	ErrWhatsAppUnableUpgrade  = errors.New("unable to upgrade WhatsApp database")
	ErrWhatsAppUnableDeviceID = errors.New("unable to get WhatsApp device ID")
	ErrWhatsAppUnableGroups   = errors.New("unable to list WhatsApp groups")
	ErrWhatsAppFailConnect    = errors.New("failed to connect to WhatsApp")
	ErrWhatsAppFailQR         = errors.New("failed to get WhatsApp QR link channel")
	ErrWhatsAppFailLink       = errors.New("failed to link with WhatsApp")
	ErrWhatsAppFailLinkDevice = errors.New("linking to WhatsApp is successful, but device ID is missing")
	ErrWhatsAppLoggedout      = errors.New("logged out from WhatsApp, please link again")
	ErrWhatsAppInvalidJID     = errors.New("cannot parse recipient JID")
	ErrWhatsAppSendingMessage = errors.New("error sending WhatsApp message")
	ErrWhatsAppDisconnected   = errors.New("WhatsApp client disconnected, will auto-reconnect")
	ErrWhatsAppOutdated       = errors.New("WhatsApp Go library version is outdated, please update")
	ErrWhatsAppBan            = errors.New("WhatsApp device is temporarily banned")

	WhatsAppQueueName        = []byte(WhatsAppQueue)
	whatsAppCli              *whatsmeow.Client
	whatsAppCliMu            sync.Mutex // guards whatsAppCli and whatsAppStore initialisation
	whatsAppStore            *sqlstore.Container
	WhatsAppVersion          = version.ReadVersion("go.mau.fi/whatsmeow")
	whatsAppGroupsMu         sync.Mutex // protects every whatsAppGroups* below and whatsAppResolvedUserIDs
	whatsAppGroupsResolved   bool       // true once groups have been successfully resolved
	whatsAppGroupsComplete   bool       // the cached resolution matched every configured name
	whatsAppGroupsPartial    bool       // it left configured names unmatched; a reconnect clears Complete, not this
	whatsAppGroupsResolvedAt time.Time  // when the cached resolution was made; re-resolve after whatsAppGroupsCacheTTL
	whatsAppResolvedUserIDs  []string   // resolved JIDs cached across poll cycles
	whatsAppGroupsWarned     string     // key of the last unmatched-names warning; "" once every name matches
	whatsAppGroupsPersisted  []string   // matched names already handed to the config rewrite this process

	// WhatsAppPairingMu hands the sqlstore from startup pairing to the runtime
	// client. Pairing holds it through Disconnect/Close so whatsAppInit
	// cannot race.
	WhatsAppPairingMu sync.Mutex

	shutdownMu sync.Mutex // guards shutdownFn
	shutdownFn func()
)

// SetShutdown registers what RequestShutdown runs; main passes the cancel of its
// context.
func SetShutdown(fn func()) {
	shutdownMu.Lock()
	defer shutdownMu.Unlock()

	shutdownFn = fn
}

// RequestShutdown runs main's normal graceful shutdown, which drains the queue on
// the way out; logger.Fatal would bypass both. For unrecoverable conditions not
// worth crashing on: LoggedOut, PairError with a nil device, and a broken dedup
// database. The exit is a failure: main's registered function latches it.
//
// A context cancel, not a SIGTERM to self: Windows supports only Kill through
// Process.Signal, so a signal there did nothing and the bot carried on. Cancelling
// twice is harmless, so repeated fatal events need no guard.
func RequestShutdown() {
	shutdownMu.Lock()
	fn := shutdownFn
	shutdownMu.Unlock()

	if fn != nil {
		fn()
	}
}

// whatsAppSender is the slice of *whatsmeow.Client the send path uses, so tests
// can drive delivery outcomes without a paired device.
type whatsAppSender interface {
	SendMessage(ctx context.Context, to types.JID, message *waE2E.Message,
		extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
}

// whatsAppGroupLister is the slice used to resolve group names to JIDs.
type whatsAppGroupLister interface {
	GetJoinedGroups(ctx context.Context) ([]*types.GroupInfo, error)
}

// WhatsAppConfig holds the per-messenger settings for the WhatsApp backend.
type WhatsAppConfig struct {
	UserIDs []string
	Groups  []string
	Retries uint
}

// WhatsApp resolves configured group names to JIDs, resends queued failures,
// then delivers ch to the configured users and groups. On init failure it drains
// ch to the queue rather than lose flagged events.
func WhatsApp(ctx context.Context, eDB *sqlitedb.Edb, ch <-chan msgtypes.Message, cfg WhatsAppConfig) (err error) {
	// Panic guard; stays nil on the resend path (see recoverMessenger).
	var inflight *msgtypes.Message

	defer func() {
		if r := recover(); r != nil {
			err = recoverMessenger(ctx, eDB, WhatsAppQueueName, ch, r, inflight)
		}
	}()

	// Cloned: group resolution appends, which would otherwise mutate
	// cfg.UserIDs' backing array.
	userIDs := slices.Clone(cfg.UserIDs)
	groups := cfg.Groups

	if len(userIDs) == 0 && len(groups) == 0 {
		queueUndelivered(ctx, eDB, WhatsAppQueueName, ch)

		return ErrWhatsAppEmptyUserIDs
	}

	// Kept open: reconnecting costs a full state resync.
	err = whatsAppInit(ctx)
	if err != nil {
		// Connect() is network I/O, so this is reachable on transient failures.
		// Already dedup-flagged: queue them or lose them forever.
		queueUndelivered(ctx, eDB, WhatsAppQueueName, ch)

		return err
	}

	// Snapshot: only whatsAppLogin replaces the global.
	whatsAppCliMu.Lock()
	cli := whatsAppCli
	whatsAppCliMu.Unlock()

	// An unpaired device never logs in, and fails its sends at once anyway.
	if cli.Store.ID != nil {
		whatsAppAwaitLogin(ctx, cli, whatsAppLoginTimeout)
	}

	logger.Debug().Msgf("Started WhatsApp messenger (%v, protocol %v)", WhatsAppVersion,
		store.GetWAVersion().String())

	rl := ratelimit.New(WhatsAppAPILimit, ratelimit.Per(WhatsAppWindow))

	userIDs, groupsPending := whatsAppEffectiveUserIDs(ctx, cli, userIDs, groups)

	var cs cycleSender

	resendQueued(ctx, eDB, WhatsAppQueueName, func(m msgtypes.Message) {
		cs.send(ctx, eDB, WhatsAppQueueName, m, func() bool {
			return processWhatsApp(ctx, cli, eDB, m, userIDs, groupsPending, rl, cfg.Retries)
		})
	})

	// Drain fully; processWhatsApp durably queues on cancelled ctx, losing nothing.
	for g := range ch {
		inflight = &g
		cs.send(ctx, eDB, WhatsAppQueueName, g, func() bool {
			return processWhatsApp(ctx, cli, eDB, g, userIDs, groupsPending, rl, cfg.Retries)
		})
		inflight = nil
	}

	return sendFailureErr(eDB, WhatsAppQueueName)
}

// markWhatsAppPermanent stops retry-go on the "impossible request" sentinels:
// nil client, not logged in, malformed JID, a number with no WhatsApp account,
// broadcast-list target, unknown server. Session, websocket and timeout errors
// stay transient, whatsmeow reconnecting between attempts.
func markWhatsAppPermanent(err error) error {
	if err == nil {
		return nil
	}

	// No session: bad for every recipient until re-pairing, so a config
	// error — queued, not dropped.
	if errors.Is(err, whatsmeow.ErrClientIsNil) || errors.Is(err, whatsmeow.ErrNotLoggedIn) {
		return markConfigErr(err)
	}

	if errors.Is(err, whatsmeow.ErrRecipientADJID) ||
		errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp) ||
		errors.Is(err, whatsmeow.ErrBroadcastListUnsupported) ||
		errors.Is(err, whatsmeow.ErrUnknownServer) {
		// Inner sentinel survives retry.Do's marker stripping.
		return retry.Unrecoverable(permanentError{err})
	}

	return err
}

// processWhatsApp sends g as plain text to each recipient JID, re-queueing on
// partial or total failure, or when groupsPending says configured groups are
// missing from userIDs. Invalid JIDs are dropped without spending rate budget.
func processWhatsApp(ctx context.Context, cli whatsAppSender, eDB *sqlitedb.Edb, g msgtypes.Message, userIDs []string,
	groupsPending bool, rl ratelimit.Limiter, retries uint,
) bool {
	// PlainMsg: Conversation rendering would interpret Markdown metacharacters.
	mRaw := truncateWithEllipsis(format.PlainMsg(g.Username, g.Subject, g.Code, g.Descriptions, g.Fields), WhatsAppMaxMessageChars)
	m := waE2E.Message{Conversation: &mRaw}

	run := newRecipientRun(g)

	for _, u := range userIDs {
		if run.skipped(u) {
			continue
		}

		// Before takeCtx: an invalid JID must not spend rate budget. The config may
		// have a plus, a JID never does.
		target, err := types.ParseJID(strings.TrimPrefix(u, "+"))
		if err != nil {
			// Never becomes valid: log loudly and drop.
			logger.Error().Msgf("%v: permanently dropping recipient %q: %v", ErrWhatsAppInvalidJID, u, err)

			run.poison(u)

			continue
		}

		// Shutdown must not wait out a token: interrupt and requeue.
		if !takeCtx(ctx, rl) {
			run.interrupt()

			break
		}

		// A send whose acknowledgement got lost may have arrived. The retry repeats
		// its ID, so that it is the same message and not a second one.
		var extra whatsmeow.SendRequestExtra

		err = retry.New(
			retry.Attempts(retries),
			retry.Context(ctx),
			retry.Delay(WhatsAppMinDelay),
		).Do(
			func() error {
				resp, err := cli.SendMessage(ctx, target, &m, extra)
				extra.ID = resp.ID

				return markWhatsAppPermanent(err)
			},
		)
		if err != nil {
			if isPermanentSendErr(err) {
				// Not on WhatsApp, broadcast unsupported or unknown server: drop,
				// don't requeue.
				logger.Error().Msgf("%v: permanently dropping recipient %q: %v", ErrWhatsAppSendingMessage, u, err)

				run.poison(u)

				continue
			}

			logger.Error().Msgf("%v: %v", ErrWhatsAppSendingMessage, err)

			// Bad for every recipient: stop, and let the cycle queue the rest.
			if run.failed(err) {
				break
			}

			continue
		}

		run.delivered(u)
	}

	// The groups are recipients this list could not name: queue the message
	// for them, skipping whoever it reached.
	if groupsPending {
		run.unreached()
	}

	return run.finish(ctx, eDB, WhatsAppQueueName, g)
}

// whatsAppConnWaiter is the slice of *whatsmeow.Client that login waiting uses.
type whatsAppConnWaiter interface {
	WaitForConnection(timeout time.Duration) bool
}

// awaitWhatsAppLogin gives Connect's login time to finish, since it returns before
// the server has accepted the session and an early group lookup or send can only
// fail. A wait that runs out just warns: sends queue on failure.
//
// Never under whatsAppCliMu. whatsmeow wakes WaitForConnection only after
// dispatching Connected, which whatsAppEventHandler needs that lock to handle.
func awaitWhatsAppLogin(ctx context.Context, cli whatsAppConnWaiter, timeout time.Duration) {
	done := make(chan bool, 1)

	// Not ctx-aware, so a stop must not wait on it; it ends by its own timeout.
	go func() { done <- cli.WaitForConnection(timeout) }()

	select {
	case ok := <-done:
		if !ok {
			logger.Warn().Msgf("WhatsApp not logged in after %v; sends may fail and be queued", timeout)
		}
	case <-ctx.Done():
	}
}

// whatsAppAwaitLogin is a test seam: reaching the call otherwise needs a socket.
var whatsAppAwaitLogin = awaitWhatsAppLogin

// awaitWhatsAppPairingDone blocks until interactive pairing releases
// WhatsAppPairingMu. Separate so its deliberately empty critical section does
// not trip linters inside whatsAppInit.
func awaitWhatsAppPairingDone() {
	WhatsAppPairingMu.Lock()
	//nolint:staticcheck // SA2001: intentional handoff barrier, no work held under lock
	WhatsAppPairingMu.Unlock()
}

// whatsAppInit idempotently logs the shared client in. No manual reconnect:
// whatsmeow has its own goroutine for that, and racing it risks a double-connect
// conflict that forces a re-link.
func whatsAppInit(ctx context.Context) error {
	// Wait for pairing to release the sqlstore.
	awaitWhatsAppPairingDone()

	whatsAppCliMu.Lock()
	defer whatsAppCliMu.Unlock()

	if whatsAppCli == nil || whatsAppStore == nil {
		logger.Debug().Msg("Initializing WhatsApp client")

		return whatsAppLogin(ctx)
	}

	return nil
}

// filterGroupsByName returns the JIDs of joined groups named in groups, which
// config loading has sorted so the lookup can binary-search, and the distinct
// configured names that matched.
func filterGroupsByName(groups []string, joined []*types.GroupInfo) ([]string, []string) {
	jids := make([]string, 0, len(groups))

	var names []string

	for _, x := range joined {
		if _, found := slices.BinarySearch(groups, x.Name); found {
			jids = append(jids, x.JID.String())

			if !slices.Contains(names, x.Name) {
				names = append(names, x.Name)
			}
		}
	}

	return jids, names
}

// whatsAppEffectiveUserIDs merges resolved group JIDs into the static user IDs,
// reporting whether configured groups are missing from the result because no
// lookup has placed them (see processWhatsApp's groupsPending).
// The TTL, rather than a process-lifetime cache, is what lets a lost membership
// stop consuming sends: a zero-match lookup keeps the last good resolution only
// until whatsAppGroupsStaleLimit after it was made. Cache state is guarded by
// whatsAppGroupsMu.
func whatsAppEffectiveUserIDs(ctx context.Context, cli whatsAppGroupLister, userIDs, groups []string) ([]string, bool) {
	if len(groups) == 0 {
		return userIDs, false
	}

	if !whatsAppGroupsNeedsResolution() {
		whatsAppGroupsMu.Lock()
		defer whatsAppGroupsMu.Unlock()

		return whatsAppResolvedUserIDs, false
	}

	userIDSize := len(userIDs)

	resolved, matched, err := whatsAppProcessGroups(ctx, cli, userIDs, groups)

	switch {
	case err != nil:
		// An untouched timestamp is what makes the next cycle retry; serve
		// the last good cache meanwhile. No stale limit here, unlike a zero
		// match: a failed lookup says nothing about membership.
		//
		// With no cache to serve, or one missing some names, the groups are
		// pending: the caller queues each message for them rather than count
		// the static recipients as complete delivery.
		whatsAppGroupsMu.Lock()
		resolvedBefore, partial := whatsAppGroupsResolved, whatsAppGroupsPartial
		if resolvedBefore {
			userIDs = whatsAppResolvedUserIDs
		}
		whatsAppGroupsMu.Unlock()

		return userIDs, !resolvedBefore || partial
	case len(matched) > 0:
		userIDs = resolved

		// Incomplete keeps resolution running every cycle, so a group joined
		// later is picked up within the hour rather than after the TTL.
		unmatched := slices.DeleteFunc(slices.Clone(groups), func(n string) bool { return slices.Contains(matched, n) })

		whatsAppGroupsMu.Lock()
		whatsAppGroupsResolved = true
		whatsAppGroupsComplete = len(unmatched) == 0
		whatsAppGroupsPartial = len(unmatched) > 0
		whatsAppGroupsResolvedAt = time.Now()
		whatsAppResolvedUserIDs = userIDs

		warn := len(unmatched) > 0 && whatsAppGroupsLatchWarning("partial", unmatched)
		if len(unmatched) == 0 {
			whatsAppGroupsWarned = "" // a full match re-arms every warning
		}

		// Once per name: a partial match re-resolves every cycle, and each
		// pass would otherwise re-read the config, or re-warn about a
		// read-only one, every hour.
		persist := slices.ContainsFunc(matched, func(n string) bool { return !slices.Contains(whatsAppGroupsPersisted, n) })
		if persist {
			whatsAppGroupsPersisted = append(whatsAppGroupsPersisted, matched...)
		}
		whatsAppGroupsMu.Unlock()

		if warn {
			logger.Warn().Msgf("WhatsApp groups not found: %v; delivering to the other configured groups and queueing their alerts for these. Verify the bot is a member and the names match exactly",
				unmatched)
		}

		// Persisted so future runs skip resolution of the matched names.
		if confFile, ok := ctx.Value(ConfFileKey).(string); persist && ok {
			whatsAppPersistResolvedGroups(confFile, resolved[userIDSize:], matched)
		}

		// The unmatched names miss these alerts until they match, and those
		// alerts are already flagged. After a config rewrite they are all that
		// is left in groups, so a restart reaches the same answer below.
		return userIDs, len(unmatched) > 0
	default:
		// Nothing matched. A list that comes back empty right after a
		// reconnect looks the same as a typo, so a recent resolution is
		// kept, like a lookup error. The untouched timestamp retries next
		// cycle. Past the stale limit the bot has most likely left the
		// groups, and sending on would only fail every cycle.
		//
		// With no resolution to serve the groups are pending, whichever the
		// cause: these alerts are already flagged, so sending them to no group
		// and queueing nothing would lose them for good.
		whatsAppGroupsMu.Lock()

		dropped := false
		pending := !whatsAppGroupsResolved || time.Since(whatsAppGroupsResolvedAt) >= whatsAppGroupsStaleLimit
		partial := whatsAppGroupsPartial

		if !pending {
			userIDs = whatsAppResolvedUserIDs
		} else {
			dropped = whatsAppGroupsResolved
			whatsAppGroupsResolved = false
			whatsAppResolvedUserIDs = nil
		}

		warn := whatsAppGroupsLatchWarning("none", groups)
		whatsAppGroupsMu.Unlock()

		if warn {
			logger.Warn().Msgf("No WhatsApp groups matched the configured names %v; verify the bot is a member and the names match exactly. Alerts for them are queued meanwhile",
				groups)
		}

		// Not latched: it happens once per cached resolution, and it is the
		// moment group delivery stops.
		if dropped {
			logger.Warn().Msgf("WhatsApp groups %v have not matched for over %v; no longer sending to them, their alerts are queued",
				groups, whatsAppGroupsStaleLimit)
		}

		return userIDs, pending || partial
	}
}

// whatsAppGroupsLatchWarning reports whether a warning about names, of the
// given kind, is new: a repeat of the last one is suppressed, so a typo warns
// once rather than every tick, while a different condition (a partial match
// turning into no match, or another name going missing) warns again. Callers
// hold whatsAppGroupsMu.
func whatsAppGroupsLatchWarning(kind string, names []string) bool {
	key := kind + "\x00" + strings.Join(names, "\x00")
	if key == whatsAppGroupsWarned {
		return false
	}

	whatsAppGroupsWarned = key

	return true
}

// whatsAppGroupsInvalidate forces a fresh group lookup next cycle, after a
// reconnect may have staled the cache, but keeps the cached JIDs: a lookup
// right after a reconnect is the likeliest to fail, and its fallback is that
// cache. Wiping it sent such a cycle's alerts to no group and queued nothing.
// Clearing Complete is the lever because whatsAppGroupsNeedsResolution reads it
// and the stale rule does not, so the resolution keeps its real age.
func whatsAppGroupsInvalidate() {
	whatsAppGroupsMu.Lock()
	whatsAppGroupsComplete = false
	whatsAppGroupsMu.Unlock()
}

// whatsAppGroupsNeedsResolution reports whether the cache is absent or stale.
func whatsAppGroupsNeedsResolution() bool {
	whatsAppGroupsMu.Lock()
	defer whatsAppGroupsMu.Unlock()

	return !whatsAppGroupsResolved || !whatsAppGroupsComplete || time.Since(whatsAppGroupsResolvedAt) > whatsAppGroupsCacheTTL
}

// whatsAppProcessGroups appends matching joined-group JIDs to userIDs and
// reports which configured names matched. A lookup error leaves userIDs
// untouched and is returned, so the caller can fall back to the cached
// resolution.
func whatsAppProcessGroups(ctx context.Context, cli whatsAppGroupLister, userIDs, groups []string) ([]string, []string, error) {
	if len(groups) == 0 {
		return userIDs, nil, nil
	}

	g, err := cli.GetJoinedGroups(ctx)
	if err != nil {
		logger.Error().Msgf("%v %v", ErrWhatsAppUnableGroups, err)

		return userIDs, nil, err
	}

	jids, names := filterGroupsByName(groups, g)

	// Clipped: appending must not write into the caller's backing array.
	userIDs = slices.Clip(userIDs)

	for _, jid := range jids {
		// Surfaced so an operator can pin it manually.
		logger.Debug().Msgf("Found WhatsApp group and mapped to ID %v", jid)

		// Already pinned in userids as well: one send, not two.
		if !slices.Contains(userIDs, jid) {
			userIDs = append(userIDs, jid)
		}
	}

	return userIDs, names, nil
}

// whatsAppPersistResolvedGroups rewrites group names as JIDs so future runs skip
// resolution. Best effort — a failure only costs another resolution.
func whatsAppPersistResolvedGroups(confFile string, jids, names []string) {
	written := rewriteConfig(confFile, "WhatsApp group resolution", func(cfg *config.TomlConfig) bool {
		// Merged into the file as it is now, not the startup snapshot, so
		// edits made since startup survive. Only matched names leave groups:
		// an unmatched one (not joined yet, mid-rename) must stay to be
		// resolved later, not vanish from the config.
		changed := false

		for _, jid := range jids {
			if !slices.Contains(cfg.WhatsApp.UserIDs, jid) {
				cfg.WhatsApp.UserIDs = append(cfg.WhatsApp.UserIDs, jid)
				changed = true
			}
		}

		kept := slices.DeleteFunc(slices.Clone(cfg.WhatsApp.Groups), func(n string) bool { return slices.Contains(names, n) })
		if len(kept) != len(cfg.WhatsApp.Groups) {
			cfg.WhatsApp.Groups = kept
			changed = true
		}

		// The 24h re-resolution lands here again; an already-persisted
		// result must not rewrite the file each time.
		return changed
	})
	if written {
		logger.Info().Msgf("WhatsApp: moved resolved groups %v into userids in %q", names, confFile)
	}
}

// OpenWhatsAppStore opens the session store, whose keys are enough to act as the
// linked device, so it is private to this user.
func OpenWhatsAppStore(ctx context.Context) (*sqlstore.Container, error) {
	sqlitedb.PrepareFile(WhatsAppDBName)

	return sqlstore.New(ctx, "sqlite", fmt.Sprintf(WhatsAppDBConnstring, WhatsAppDBName), nil)
}

// whatsAppLogin opens the store, loads the first device and connects. Globals
// are published only on full success, so a failed attempt leaves a clean slate.
func whatsAppLogin(ctx context.Context) error {
	// Partial 3-month sync, to shrink the first-link cost.
	store.DeviceProps.RequireFullSync = new(false)

	store.DeviceProps.Os = new(WhatsAppOS)
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()

	storeContainer, err := OpenWhatsAppStore(ctx)
	if err != nil {
		logger.Error().Msgf("%v: %v", ErrWhatsAppUnableConnect, err)

		return err
	}

	err = storeContainer.Upgrade(ctx)
	if err != nil {
		// Not yet published: close it or the retry leaks the sqlite handle.
		_ = storeContainer.Close()

		logger.Error().Msgf("%v: %v", ErrWhatsAppUnableUpgrade, err)

		return err
	}

	// Single-session only.
	device, err := storeContainer.GetFirstDevice(ctx)
	if err != nil {
		_ = storeContainer.Close()

		logger.Error().Msgf("%v: %v", ErrWhatsAppUnableDeviceID, err)

		return err
	}

	whatsAppStore = storeContainer
	whatsAppCli = whatsmeow.NewClient(device, nil)
	whatsAppCli.EnableAutoReconnect = true
	whatsAppCli.AutoTrustIdentity = true
	whatsAppCli.AddEventHandler(whatsAppEventHandler)

	err = whatsAppCli.Connect()
	if err != nil {
		// Release and reset, so the retry starts clean.
		_ = storeContainer.Close()
		whatsAppStore = nil
		whatsAppCli = nil

		logger.Error().Msgf("%v: %v", ErrWhatsAppFailConnect, err)

		return err
	}

	return nil
}

// whatsAppEventHandler is the runtime whatsmeow callback. LoggedOut and a
// device-less PairError delete the session and request graceful shutdown;
// stream replacement invalidates the group cache.
func whatsAppEventHandler(rawEvt any) {
	// Snapshot: whatsmeow fires callbacks outside init.
	whatsAppCliMu.Lock()
	cli := whatsAppCli
	whatsAppCliMu.Unlock()

	if cli == nil {
		return
	}

	switch evt := rawEvt.(type) {
	case *events.OfflineSyncPreview:
		logger.Debug().Msgf("WhatsApp offline sync preview: %v messages, %v receipts, %v notifications, %v app data changes",
			evt.Messages, evt.Receipts, evt.Notifications, evt.AppDataChanges)
	case *events.HistorySync:
		logger.Debug().Msg("WhatsApp history sync")
	case *events.OfflineSyncCompleted:
		logger.Debug().Msg("WhatsApp offline sync completed")
	case *events.AppStateSyncComplete:
		if len(cli.Store.PushName) > 0 && evt.Name == appstate.WAPatchCriticalBlock {
			SendPresenceBounded(cli, types.PresenceAvailable)
			SendPresenceBounded(cli, types.PresenceUnavailable)
		}

		logger.Debug().Msg("WhatsApp app state sync completed")
	case *events.Connected, *events.PushNameSetting:
		if len(cli.Store.PushName) > 0 {
			SendPresenceBounded(cli, types.PresenceAvailable)
			SendPresenceBounded(cli, types.PresenceUnavailable)
		}
	case *events.PairError:
		// Fatal only when unpaired: a healthy client can see a spurious
		// PairError from a stale attempt and must not self-logout.
		if cli.Store.ID == nil {
			RemoveWhatsAppSession()

			logger.Error().Msgf("%v — requesting shutdown", ErrWhatsAppFailLinkDevice)
			RequestShutdown()
		} else {
			logger.Warn().Msgf("Ignoring WhatsApp pairing error on an already-paired client: %v", evt.Error)
		}
	case *events.PairSuccess:
		if cli.Store.ID == nil {
			RemoveWhatsAppSession()

			logger.Error().Msgf("%v — requesting shutdown", ErrWhatsAppFailLinkDevice)
			RequestShutdown()
		} else {
			logger.Debug().Msg("WhatsApp device successfully paired")
		}
	case *events.LoggedOut:
		RemoveWhatsAppSession()

		logger.Error().Msgf("%v — requesting shutdown", ErrWhatsAppLoggedout)
		RequestShutdown()
	case *events.Disconnected:
		logger.Debug().Msgf("%v", ErrWhatsAppDisconnected)
	case *events.StreamReplaced, *events.KeepAliveTimeout:
		logger.Debug().Msgf("%v", ErrWhatsAppDisconnected)

		whatsAppGroupsInvalidate()
	case *events.ClientOutdated:
		logger.Error().Msgf("%v", ErrWhatsAppOutdated)
	case *events.TemporaryBan:
		duration := durafmt.Parse(evt.Expire).String()
		logger.Error().Msgf("%v: code %v / expire %v", ErrWhatsAppBan, evt.Code, duration)
	default:
	}
}

// RemoveWhatsAppSession deletes the paired-device store so the next run links
// afresh. Failing silently would have callers telling the operator to re-link
// while the dead session persists, looping on the same fatal event.
func RemoveWhatsAppSession() {
	if err := removeWhatsAppSession(WhatsAppDBName); err != nil {
		logger.Error().Msgf("Unable to remove the WhatsApp session store %q: %v — delete it manually before restarting, or the next run will reuse the dead session",
			WhatsAppDBName, err)
	}
}

// removeWhatsAppSession is the testable core. An absent store counts as
// success: repeated fatal events race each other through here. The WAL
// sidecars go too, as SQLite would replay a stale -wal into a fresh store of
// the same name; the store itself goes last so a failure leaves it visible.
func removeWhatsAppSession(path string) error {
	var errs []error

	for _, p := range []string{path + "-wal", path + "-shm", path} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// isWriteable reports whether path opens for writing.
func isWriteable(path string) bool {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return false
	}

	_ = f.Close()

	return true
}
