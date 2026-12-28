// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package messenger

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/queue"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.uber.org/ratelimit"
)

// stubWhatsAppSender returns a scripted error per recipient JID, so the send
// path can be driven through outcomes a real client cannot reach without a
// paired device.
type stubWhatsAppSender struct {
	errs     map[string]error
	sent     []string
	ids      []types.MessageID
	lostAcks int // how many first sends time out waiting for the server's reply
}

func (s *stubWhatsAppSender) SendMessage(_ context.Context, to types.JID, _ *waE2E.Message,
	extra ...whatsmeow.SendRequestExtra,
) (whatsmeow.SendResponse, error) {
	s.sent = append(s.sent, to.String())

	// Like the library: an ID of its own unless given one, reported on failure too.
	id := "generated-" + strconv.Itoa(len(s.sent))
	if len(extra) > 0 && extra[0].ID != "" {
		id = extra[0].ID
	}

	s.ids = append(s.ids, id)

	if len(s.sent) <= s.lostAcks {
		return whatsmeow.SendResponse{ID: id}, whatsmeow.ErrMessageTimedOut
	}

	return whatsmeow.SendResponse{ID: id}, s.errs[to.String()]
}

// stubGroupLister returns a fixed set of joined groups.
type stubGroupLister struct {
	groups []*types.GroupInfo
	err    error
	calls  int
}

func (s *stubGroupLister) GetJoinedGroups(_ context.Context) ([]*types.GroupInfo, error) {
	s.calls++

	return s.groups, s.err
}

// resetWhatsAppGroupCache clears the process-wide group-resolution cache and
// restores it afterwards. The cache is keyed by nothing — it is a single set of
// globals — so tests that touch it must not run in parallel.
func resetWhatsAppGroupCache(t *testing.T) {
	t.Helper()

	whatsAppGroupsMu.Lock()
	origResolved, origAt, origComplete := whatsAppGroupsResolved, whatsAppGroupsResolvedAt, whatsAppGroupsComplete
	origIDs, origWarned, origPersisted := whatsAppResolvedUserIDs, whatsAppGroupsWarned, whatsAppGroupsPersisted
	origPartial := whatsAppGroupsPartial
	whatsAppGroupsResolved, whatsAppGroupsComplete, whatsAppResolvedUserIDs, whatsAppGroupsWarned = false, false, nil, ""
	whatsAppGroupsPartial = false
	whatsAppGroupsMu.Unlock()

	t.Cleanup(func() {
		whatsAppGroupsMu.Lock()
		whatsAppGroupsResolved, whatsAppGroupsResolvedAt, whatsAppGroupsComplete = origResolved, origAt, origComplete
		whatsAppResolvedUserIDs, whatsAppGroupsWarned, whatsAppGroupsPersisted = origIDs, origWarned, origPersisted
		whatsAppGroupsPartial = origPartial
		whatsAppGroupsMu.Unlock()
	})
}

// TestWhatsAppPoisonedRecipientRecordedInSkipRecipients: ErrUnknownServer is a
// "request is impossible" sentinel, so the recipient is dropped rather than
// requeued — but it must still reach SkipRecipients, or every retry re-attempts
// it until MaxQueueAge. The transient second recipient forces the requeue.
// Not parallel: reads package-level client globals.
func TestWhatsAppPoisonedRecipientRecordedInSkipRecipients(t *testing.T) {
	const (
		dead  = "111@s.whatsapp.net"
		flaky = "222@s.whatsapp.net"
	)

	cli := &stubWhatsAppSender{errs: map[string]error{
		dead:  whatsmeow.ErrUnknownServer,
		flaky: errors.New("websocket disconnected"),
	}}

	eDB, err := sqlitedb.New(context.Background(), filepath.Join(t.TempDir(), "wa-poison.db.sqlite"))
	if err != nil {
		t.Fatalf("sqlitedb.New() failed: %v", err)
	}

	defer eDB.Close() //nolint:errcheck

	g := msgtypes.Message{
		Username:     "u",
		Subject:      "wa-poison",
		Descriptions: []string{"D"},
		Fields:       []string{"A"},
	}

	processWhatsApp(context.Background(), cli, eDB, g, []string{dead, flaky}, false, ratelimit.New(1000), 1)

	failed := queue.FetchFailedMsgs(context.Background(), eDB, WhatsAppQueueName)
	if len(failed) != 1 {
		t.Fatalf("FetchFailedMsgs = %+v, want the message requeued for the transient failure", failed)
	}

	if !slices.Contains(failed[0].Msg.SkipRecipients, dead) {
		t.Errorf("SkipRecipients = %v, want the permanently-failed recipient recorded; otherwise it is re-attempted every cycle until MaxQueueAge",
			failed[0].Msg.SkipRecipients)
	}
}

// TestWhatsAppEffectiveUserIDsDropsCacheOnZeroMatches: no matching group means
// the bot was removed or the name is a typo. That must count as a failed
// resolution — caching an unchanged list would keep sending to groups the bot
// has left, churning the queue until MaxQueueAge. Hence strictly greater, since
// equal length means nothing was appended.
// Not parallel: writes the package-level group-resolution cache.
func TestWhatsAppEffectiveUserIDsDropsCacheOnZeroMatches(t *testing.T) {
	resetWhatsAppGroupCache(t)

	userIDs := []string{"111@s.whatsapp.net"}

	// Joined, but not one the configuration names.
	other := types.JID{User: "9990001", Server: types.GroupServer}
	cli := &stubGroupLister{groups: []*types.GroupInfo{{JID: other, Name: "Some Other Group"}}}

	got, _ := whatsAppEffectiveUserIDs(context.Background(), cli, userIDs, []string{"Razred 5.a"})

	if !slices.Equal(got, userIDs) {
		t.Errorf("effective user IDs = %v, want the configured IDs unchanged", got)
	}

	whatsAppGroupsMu.Lock()
	resolved, cached := whatsAppGroupsResolved, whatsAppResolvedUserIDs
	whatsAppGroupsMu.Unlock()

	if resolved {
		t.Error("zero group matches were cached as a successful resolution; a stale cache keeps sending to groups the bot has left")
	}

	if cached != nil {
		t.Errorf("stale resolution %v was retained after zero matches", cached)
	}
}

// TestWhatsAppReconnectKeepsGroupFallback: KeepAliveTimeout and StreamReplaced
// are routine, and the group lookup right after one is the likeliest to fail.
// Wiping the cache on those events left that failed lookup nothing to fall back
// on, so the cycle's alerts reached no group and nothing was queued. The event
// must force a fresh lookup while keeping the cached JIDs as the fallback.
// Not parallel: writes the package-level group-resolution cache.
func TestWhatsAppReconnectKeepsGroupFallback(t *testing.T) {
	static := []string{"111@s.whatsapp.net"}
	cached := []string{"111@s.whatsapp.net", "9990001@g.us"}

	setGroupCache(t, cached, time.Now())

	whatsAppGroupsInvalidate()

	if !whatsAppGroupsNeedsResolution() {
		t.Fatal("a reconnect did not force a fresh group lookup")
	}

	lister := &stubGroupLister{err: errors.New("usync timeout")}

	got, pending := whatsAppEffectiveUserIDs(context.Background(), lister, static, []string{"Razred 5.a"})
	if lister.calls != 1 {
		t.Errorf("GetJoinedGroups called %d times, want 1", lister.calls)
	}

	if !slices.Equal(got, cached) || pending {
		t.Errorf("whatsAppEffectiveUserIDs() = %v, pending %v; want the cached resolution %v, not pending", got, pending, cached)
	}
}

// TestWhatsAppUnresolvedGroupsQueueMessage: a failed lookup with no cache (the
// first cycle after a restart), or one that matched nothing, left the groups out
// of the recipient list, so their alerts were neither sent nor queued — and a
// groups-only config "delivered" to nobody. The message must be queued for the
// groups, skipping the static recipients it did reach.
// Not parallel: writes the package-level group-resolution cache.
func TestWhatsAppUnresolvedGroupsQueueMessage(t *testing.T) {
	resetWhatsAppGroupCache(t)

	static := "111@s.whatsapp.net"
	failing := &stubGroupLister{err: errors.New("usync timeout")}
	other := &stubGroupLister{groups: []*types.GroupInfo{{JID: types.JID{User: "9990001", Server: types.GroupServer}, Name: "Some Other Group"}}}

	for _, tt := range []struct {
		lister  *stubGroupLister
		name    string
		userIDs []string
	}{
		{name: "lookup failed, with static recipients", lister: failing, userIDs: []string{static}},
		{name: "lookup failed, groups only", lister: failing},
		{name: "nothing matched, with static recipients", lister: other, userIDs: []string{static}},
		{name: "nothing matched, groups only", lister: other},
		{name: "empty list, groups only", lister: &stubGroupLister{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, pending := whatsAppEffectiveUserIDs(context.Background(), tt.lister, tt.userIDs, []string{"Razred 5.a"})
			if !pending {
				t.Fatalf("whatsAppEffectiveUserIDs() = %v, not pending; the unresolved groups would be skipped silently", got)
			}

			eDB, err := sqlitedb.New(context.Background(), filepath.Join(t.TempDir(), "wa-pending.db.sqlite"))
			if err != nil {
				t.Fatalf("sqlitedb.New() failed: %v", err)
			}

			defer eDB.Close() //nolint:errcheck

			g := msgtypes.Message{Username: "u", Subject: "wa-pending", Descriptions: []string{"D"}, Fields: []string{"A"}}

			processWhatsApp(context.Background(), &stubWhatsAppSender{}, eDB, g, got, pending, ratelimit.New(1000), 1)

			failed := queue.FetchFailedMsgs(context.Background(), eDB, WhatsAppQueueName)
			if len(failed) != 1 {
				t.Fatalf("FetchFailedMsgs = %+v, want the message queued for the unresolved groups", failed)
			}

			if want := tt.userIDs; !slices.Equal(failed[0].Msg.SkipRecipients, want) {
				t.Errorf("SkipRecipients = %v, want %v: reached recipients must not get it twice", failed[0].Msg.SkipRecipients, want)
			}
		})
	}
}

// TestWhatsAppPartialMatchQueuesForMissingGroups: a group the lookup could not
// place misses the alert like any other unresolved one, and the matched names
// reaching their groups does not change that. The message is queued for it,
// whatever a later lookup says, until it matches.
// Not parallel: writes the package-level group-resolution cache.
func TestWhatsAppPartialMatchQueuesForMissingGroups(t *testing.T) {
	resetWhatsAppGroupCache(t)

	const (
		static = "111@s.whatsapp.net"
		found  = "9990001@g.us"
		late   = "9990002@g.us"
	)

	groups := []string{"Razred 5.a", "Razred 5.b"}
	groupA := &types.GroupInfo{JID: types.JID{User: "9990001", Server: types.GroupServer}, Name: "Razred 5.a"}
	groupB := &types.GroupInfo{JID: types.JID{User: "9990002", Server: types.GroupServer}, Name: "Razred 5.b"}

	lookup := func(lister *stubGroupLister) ([]string, bool) {
		return whatsAppEffectiveUserIDs(context.Background(), lister, []string{static}, groups)
	}

	got, pending := lookup(&stubGroupLister{groups: []*types.GroupInfo{groupA}})
	if !pending {
		t.Fatalf("partial match = %v, not pending; the missing group's alert would be lost", got)
	}

	eDB, err := sqlitedb.New(context.Background(), filepath.Join(t.TempDir(), "wa-partial.db.sqlite"))
	if err != nil {
		t.Fatalf("sqlitedb.New() failed: %v", err)
	}

	defer eDB.Close() //nolint:errcheck

	g := msgtypes.Message{Username: "u", Subject: "wa-partial", Descriptions: []string{"D"}, Fields: []string{"A"}}

	cli := &stubWhatsAppSender{}
	processWhatsApp(context.Background(), cli, eDB, g, got, pending, ratelimit.New(1000), 1)

	if want := []string{static, found}; !slices.Equal(cli.sent, want) {
		t.Errorf("sent to %v, want %v", cli.sent, want)
	}

	failed := queue.FetchFailedMsgs(context.Background(), eDB, WhatsAppQueueName)
	if len(failed) != 1 {
		t.Fatalf("FetchFailedMsgs = %+v, want the message queued for the missing group", failed)
	}

	// The cached fallbacks serve the same partial list, so they stay pending.
	if _, pending := lookup(&stubGroupLister{err: errors.New("usync timeout")}); !pending {
		t.Error("a failed lookup over a partial cache is not pending")
	}

	if _, pending := lookup(&stubGroupLister{}); !pending {
		t.Error("an empty list over a partial cache is not pending")
	}

	// The group turns up: the queued row reaches it and nobody else twice.
	got, pending = lookup(&stubGroupLister{groups: []*types.GroupInfo{groupA, groupB}})
	if pending {
		t.Errorf("full match = %v, still pending", got)
	}

	cli = &stubWhatsAppSender{}
	processWhatsApp(context.Background(), cli, eDB, failed[0].Msg, got, pending, ratelimit.New(1000), 1)

	if want := []string{late}; !slices.Equal(cli.sent, want) {
		t.Errorf("resend went to %v, want only %v", cli.sent, want)
	}
}

// stubConnWaiter records the wait and answers as scripted, or blocks on block.
type stubConnWaiter struct {
	block   chan struct{}
	timeout time.Duration
	calls   int
	result  bool
}

func (s *stubConnWaiter) WaitForConnection(timeout time.Duration) bool {
	s.calls++
	s.timeout = timeout

	if s.block != nil {
		<-s.block
	}

	return s.result
}

// A login that does not arrive only warns: sends queue on failure, so the wait
// must neither fail the cycle nor outlast its bound.
func TestAwaitWhatsAppLoginPassesItsBound(t *testing.T) {
	t.Parallel()

	for _, result := range []bool{true, false} {
		w := &stubConnWaiter{result: result}

		awaitWhatsAppLogin(t.Context(), w, time.Minute)

		if w.calls != 1 || w.timeout != time.Minute {
			t.Errorf("result %v: WaitForConnection called %d times with %v, want once with %v", result, w.calls, w.timeout, time.Minute)
		}
	}
}

// WaitForConnection knows nothing of ctx, and a stop must not wait out its bound:
// a container's stop timeout can be shorter.
func TestAwaitWhatsAppLoginYieldsToShutdown(t *testing.T) {
	t.Parallel()

	block := make(chan struct{})
	defer close(block)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	done := make(chan struct{})

	go func() {
		defer close(done)

		awaitWhatsAppLogin(ctx, &stubConnWaiter{block: block}, time.Hour)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("awaitWhatsAppLogin() ignored a cancelled context")
	}
}

// whatsmeow wakes WaitForConnection only after dispatching Connected, which
// whatsAppEventHandler needs whatsAppCliMu to handle. Waiting under the lock would
// stall every startup for the whole timeout, and then report failure.
// Not parallel: writes the package-level client globals and the seam.
func TestWhatsAppWaitsForLoginOutsideTheClientLock(t *testing.T) {
	container, err := sqlstore.New(t.Context(), "sqlite", "file:wa-login?mode=memory&cache=shared&_pragma=foreign_keys(1)", nil)
	if err != nil {
		t.Fatalf("sqlstore.New() failed: %v", err)
	}

	if err := container.Upgrade(t.Context()); err != nil {
		t.Fatalf("Upgrade() failed: %v", err)
	}

	device, err := container.GetFirstDevice(t.Context())
	if err != nil {
		t.Fatalf("GetFirstDevice() failed: %v", err)
	}

	whatsAppCliMu.Lock()
	origCli, origStore, origWait := whatsAppCli, whatsAppStore, whatsAppAwaitLogin
	whatsAppCli, whatsAppStore = whatsmeow.NewClient(device, nil), container
	cli := whatsAppCli
	whatsAppCliMu.Unlock()

	t.Cleanup(func() {
		whatsAppCliMu.Lock()
		whatsAppCli, whatsAppStore, whatsAppAwaitLogin = origCli, origStore, origWait
		whatsAppCliMu.Unlock()
	})

	calls := 0
	whatsAppAwaitLogin = func(_ context.Context, _ whatsAppConnWaiter, timeout time.Duration) {
		calls++

		if timeout != whatsAppLoginTimeout {
			t.Errorf("waited with %v, want %v", timeout, whatsAppLoginTimeout)
		}

		if !whatsAppCliMu.TryLock() {
			t.Error("waited for login holding whatsAppCliMu, which the Connected event needs")

			return
		}

		whatsAppCliMu.Unlock()
	}

	run := func() {
		eDB, err := sqlitedb.New(t.Context(), filepath.Join(t.TempDir(), "wa-login.db"))
		if err != nil {
			t.Fatalf("sqlitedb.New() failed: %v", err)
		}

		defer eDB.Close() //nolint:errcheck

		ch := make(chan msgtypes.Message)
		close(ch)

		if err := WhatsApp(t.Context(), eDB, ch, WhatsAppConfig{UserIDs: []string{"111@s.whatsapp.net"}, Retries: 1}); err != nil {
			t.Errorf("WhatsApp() = %v", err)
		}
	}

	// Unpaired: no login can arrive, so nothing is worth waiting for.
	run()

	if calls != 0 {
		t.Errorf("waited %d times on an unpaired device, want 0", calls)
	}

	cli.Store.ID = &types.JID{User: "111", Server: types.DefaultUserServer}

	run()

	if calls != 1 {
		t.Errorf("waited %d times on a paired device, want 1", calls)
	}
}

// The config's "+385…", long the documented form, loses its plus for the lookup:
// a JID never has one. Bookkeeping keeps the config's spelling, because queued
// messages list recipients that way.
func TestWhatsAppStripsPlusFromNumbers(t *testing.T) {
	t.Parallel()

	const (
		configured = "+385911234567@s.whatsapp.net"
		flaky      = "385910000000@s.whatsapp.net"
	)

	eDB, err := sqlitedb.New(t.Context(), filepath.Join(t.TempDir(), "wa-plus.db.sqlite"))
	if err != nil {
		t.Fatalf("sqlitedb.New() failed: %v", err)
	}

	defer eDB.Close() //nolint:errcheck

	cli := &stubWhatsAppSender{errs: map[string]error{flaky: errors.New("websocket: close 1006")}}

	processWhatsApp(t.Context(), cli, eDB, msgtypes.Message{Username: "u", Subject: "s"},
		[]string{configured, flaky}, false, ratelimit.NewUnlimited(), 1)

	if want := []string{"385911234567@s.whatsapp.net", flaky}; !slices.Equal(cli.sent, want) {
		t.Errorf("sent to %v, want %v", cli.sent, want)
	}

	got := queue.FetchFailedMsgs(t.Context(), eDB, WhatsAppQueueName)
	if len(got) != 1 || !slices.Equal(got[0].Msg.SkipRecipients, []string{configured}) {
		t.Errorf("requeued %+v, want one message skipping %q; otherwise it is sent there twice", got, configured)
	}
}

// A send whose acknowledgement got lost may well have arrived. Its retry must
// repeat the message ID, so that it is the same message and not a second one.
func TestWhatsAppRetryRepeatsMessageID(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		cli := &stubWhatsAppSender{lostAcks: 1}

		processWhatsApp(t.Context(), cli, nil, msgtypes.Message{Username: "u", Subject: "s"},
			[]string{"385911234567@s.whatsapp.net", "385910000000@s.whatsapp.net"}, false, ratelimit.NewUnlimited(), 3)

		if len(cli.ids) != 3 || cli.ids[0] != cli.ids[1] || cli.ids[2] == cli.ids[0] {
			t.Errorf("message IDs = %v, want the retry to repeat the first and the next recipient to get its own", cli.ids)
		}
	})
}
