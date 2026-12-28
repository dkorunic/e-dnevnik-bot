// SPDX-FileCopyrightText: 2025 Dinko Korunic
// SPDX-License-Identifier: MIT

package messenger

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dkorunic/e-dnevnik-bot/internal/config"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/queue"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
	"github.com/go-telegram/bot"
	"go.uber.org/ratelimit"
)

// TestProcessTelegram must not run in parallel — it writes the package-level telegramCli global.
func TestProcessTelegram(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()

	opts := []bot.Option{
		bot.WithServerURL(server.URL),
	}
	b, err := bot.New("test-token", opts...)
	if err != nil {
		t.Fatalf("Unable to create Telegram bot: %v", err)
	}
	telegramCli = b

	msg := msgtypes.Message{
		Username:     "testuser",
		Subject:      "Test Subject",
		Descriptions: []string{"desc1"},
		Fields:       []string{"field1"},
	}

	rl := ratelimit.New(1)

	tmpdir, err := os.MkdirTemp("", "test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpdir)

	eDB, err := sqlitedb.New(context.Background(), tmpdir)
	if err != nil {
		t.Fatal(err)
	}
	defer eDB.Close()

	processTelegram(context.Background(), eDB, msg, []string{"12345"}, rl, 1)
}

// TestProcessTelegramMigrateRemapsAndPersists verifies that a chat migrated
// to a supergroup is remapped in-process (message delivered to the new ID
// immediately), persisted to the config file, and followed on subsequent
// sends without another migrate round-trip.
// NOTE: must not run in parallel — it writes package-level telegramCli,
// telegramMigratedIDs and logger globals.
func TestProcessTelegramMigrateRemapsAndPersists(t *testing.T) {
	const (
		oldChatID = "12345"
		newChatID = "-1001234567890"
	)

	var (
		mu     sync.Mutex
		sentTo = map[int64]int{}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if strings.HasSuffix(r.URL.Path, "/getMe") {
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"test"}}`)

			return
		}

		// go-telegram/bot posts multipart form data.
		chatID, _ := strconv.ParseInt(r.FormValue("chat_id"), 10, 64)

		mu.Lock()
		sentTo[chatID]++
		mu.Unlock()

		if chatID == 12345 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-1001234567890}}`)

			return
		}

		_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	defer server.Close()

	b, err := bot.New("test-token", bot.WithServerURL(server.URL))
	if err != nil {
		t.Fatalf("Unable to create Telegram bot: %v", err)
	}
	telegramCli = b

	defer func() {
		telegramMigratedIDsMu.Lock()
		telegramMigratedIDs = map[string]string{}
		telegramMigratedIDsMu.Unlock()
	}()

	// Config file the remap is persisted to.
	confFile := t.TempDir() + "/config.toml"
	conf := "[[user]]\nusername = \"test@skole.hr\"\npassword = \"x\"\n\n" +
		"[telegram]\ntoken = \"123456789:AABBCCDDEEFFGGHHIIJJKKLLMMNNOOPPQQR\"\nchatids = [\"" + oldChatID + "\"]\n"

	if err := os.WriteFile(confFile, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.WithValue(context.Background(), ConfFileKey, confFile)

	eDB, err := sqlitedb.New(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer eDB.Close() //nolint:errcheck

	msg := msgtypes.Message{
		Username:     "testuser",
		Subject:      "Test Subject",
		Descriptions: []string{"desc1"},
		Fields:       []string{"field1"},
	}

	rl := ratelimit.New(1000)

	// First send: migrate error, inline remap + resend to the supergroup.
	processTelegram(ctx, eDB, msg, []string{oldChatID}, rl, 1)

	// Second send: remap comes from the in-process map — no migrate round-trip.
	processTelegram(ctx, eDB, msg, []string{oldChatID}, rl, 1)

	mu.Lock()
	defer mu.Unlock()

	if sentTo[12345] != 1 {
		t.Errorf("old chat should see exactly one (migrate-failing) attempt, got %d", sentTo[12345])
	}

	if sentTo[-1001234567890] != 2 {
		t.Errorf("supergroup should receive both sends after remap, got %d", sentTo[-1001234567890])
	}

	telegramMigratedIDsMu.Lock()
	gotNew := telegramMigratedIDs[oldChatID]
	telegramMigratedIDsMu.Unlock()

	if gotNew != newChatID {
		t.Errorf("in-process remap = %q, want %q", gotNew, newChatID)
	}

	if failed := queue.FetchFailedMsgs(context.Background(), eDB, TelegramQueueName); len(failed) != 0 {
		t.Errorf("nothing should be queued after a successful remap, got %d", len(failed))
	}

	// The config file must carry the new chat ID.
	rewritten, err := config.LoadConfig(confFile)
	if err != nil {
		t.Fatalf("LoadConfig of rewritten config failed: %v", err)
	}

	if len(rewritten.Telegram.ChatIDs) != 1 || rewritten.Telegram.ChatIDs[0] != newChatID {
		t.Errorf("persisted chat IDs = %v, want [%q]", rewritten.Telegram.ChatIDs, newChatID)
	}
}

// TestProcessTelegramMigrateSkipsBothIDs: a message delivered to a migrated
// chat but requeued for another recipient must remember the new ID too. After
// a restart the config lists only the new ID, and the old one alone in
// SkipRecipients would send the alert to the supergroup a second time.
// NOTE: must not run in parallel — it writes package-level telegramCli and
// telegramMigratedIDs.
func TestProcessTelegramMigrateSkipsBothIDs(t *testing.T) {
	const (
		oldChatID  = "12345"
		newChatID  = "-1001234567890"
		failChatID = "777"
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.FormValue("chat_id") {
		case oldChatID:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-1001234567890}}`)
		case failChatID:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":500,"description":"Internal Server Error"}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
		}
	}))
	defer server.Close()

	b, err := bot.New("test-token", bot.WithServerURL(server.URL), bot.WithSkipGetMe())
	if err != nil {
		t.Fatalf("Unable to create Telegram bot: %v", err)
	}
	telegramCli = b

	defer func() {
		telegramMigratedIDsMu.Lock()
		telegramMigratedIDs = map[string]string{}
		telegramMigratedIDsMu.Unlock()
	}()

	eDB, err := sqlitedb.New(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer eDB.Close() //nolint:errcheck

	msg := msgtypes.Message{Username: "testuser", Subject: "Test Subject", Descriptions: []string{"d"}, Fields: []string{"f"}}

	processTelegram(context.Background(), eDB, msg, []string{oldChatID, failChatID}, ratelimit.New(1000), 1)

	queued := queue.FetchFailedMsgs(context.Background(), eDB, TelegramQueueName)
	if len(queued) != 1 {
		t.Fatalf("queued %d messages, want 1 (the transient failure)", len(queued))
	}

	skip := queued[0].Msg.SkipRecipients
	if !slices.Contains(skip, oldChatID) || !slices.Contains(skip, newChatID) {
		t.Errorf("SkipRecipients = %v, want both %q and %q", skip, oldChatID, newChatID)
	}
}

// TestTelegramInit must not run in parallel — telegramInit() writes the package-level telegramCli global.
func TestTelegramInit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()

	opts := []bot.Option{
		bot.WithServerURL(server.URL),
	}
	b, err := bot.New("test-token", opts...)
	if err != nil {
		t.Fatalf("Unable to create Telegram bot: %v", err)
	}

	seedTelegramClient(t, b, "test-token")

	if err := telegramInit("test-token"); err != nil {
		t.Fatalf("telegramInit() error = %v", err)
	}
}

// seedTelegramClient publishes a client together with the credentials it was
// built from, the way telegramInit does. Seeding the client alone leaves the
// guard unset, so the next telegramInit treats the token as changed and rebuilds
// through bot.New — against the live API, since only the seeded client carries
// the test server URL.
func seedTelegramClient(t *testing.T, b *bot.Bot, token string) {
	t.Helper()

	telegramMu.Lock()
	orig := telegramCli
	origCreds := telegramCreds
	telegramCli = b
	telegramCreds.record(token)
	telegramMu.Unlock()

	t.Cleanup(func() {
		telegramMu.Lock()
		telegramCli = orig
		telegramCreds = origCreds
		telegramMu.Unlock()
	})
}

// TestProcessTelegramPoisonKeyedOnConfiguredChatID: after a migration the loop
// sends to the new supergroup ID while the config — and so every later retry
// list — still holds the original. Recording the migrated ID means the skip
// never matches, and the requeued message re-attempts a recipient it has already
// given up on, every cycle until MaxQueueAge.
//
// The remap is seeded to an unparseable ID so the poison happens in ParseInt
// with no client involved; the point is the bookkeeping key, not the failure.
// NOTE: must not call t.Parallel() — writes the package-level telegramMigratedIDs.
func TestProcessTelegramPoisonKeyedOnConfiguredChatID(t *testing.T) {
	const configuredID = "123456789"

	telegramMigratedIDsMu.Lock()
	orig := telegramMigratedIDs
	telegramMigratedIDs = map[string]string{configuredID: "migrated-and-broken"}
	telegramMigratedIDsMu.Unlock()

	t.Cleanup(func() {
		telegramMigratedIDsMu.Lock()
		telegramMigratedIDs = orig
		telegramMigratedIDsMu.Unlock()
	})

	eDB, err := sqlitedb.New(context.Background(), t.TempDir()+"/telegram-poison.db")
	if err != nil {
		t.Fatal(err)
	}

	defer eDB.Close() //nolint:errcheck

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	g := msgtypes.Message{
		Username:     "u",
		Subject:      "poison-after-migration",
		Descriptions: []string{"D"},
		Fields:       []string{"A"},
	}

	processTelegram(ctx, eDB, g, []string{configuredID, "987654321"}, ratelimit.New(1000), 1)

	failed := queue.FetchFailedMsgs(context.Background(), eDB, TelegramQueueName)
	if len(failed) != 1 {
		t.Fatalf("FetchFailedMsgs = %+v, want the message requeued once", failed)
	}

	if !slices.Contains(failed[0].Msg.SkipRecipients, configuredID) {
		t.Errorf("SkipRecipients = %v, want the *configured* chat ID %q; recording the migrated ID instead means the skip never matches the recipient list on retry",
			failed[0].Msg.SkipRecipients, configuredID)
	}
}

// TestProcessTelegramStopsOnRevokedToken: a 401 is bad for every chat, so the
// recipient loop must stop at the first one and requeue, rather than send the
// same rejected token to each chat — and processTelegram must report it so the
// cycle queues the remaining messages unsent.
// NOTE: must not run in parallel — it writes package-level telegramCli.
func TestProcessTelegramStopsOnRevokedToken(t *testing.T) {
	var calls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
	}))
	defer server.Close()

	b, err := bot.New("test-token", bot.WithServerURL(server.URL), bot.WithSkipGetMe())
	if err != nil {
		t.Fatalf("Unable to create Telegram bot: %v", err)
	}
	telegramCli = b

	eDB, err := sqlitedb.New(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer eDB.Close() //nolint:errcheck

	msg := msgtypes.Message{Username: "u", Subject: "s", Descriptions: []string{"d"}, Fields: []string{"f"}}

	if !processTelegram(context.Background(), eDB, msg, []string{"111", "222", "333"}, ratelimit.New(1000), 3) {
		t.Error("processTelegram did not report the config error; the cycle would keep sending with a revoked token")
	}

	if got := calls.Load(); got != 1 {
		t.Errorf("server saw %d sends, want 1 — the loop must stop at the first rejected token", got)
	}

	queued := queue.FetchFailedMsgs(context.Background(), eDB, TelegramQueueName)
	if len(queued) != 1 || len(queued[0].Msg.SkipRecipients) != 0 {
		t.Errorf("queued %+v, want the message once with no recipient skipped", queued)
	}
}

// The library decodes the new ID into an int, which a 32-bit build cannot do for
// any supergroup: there the upgrade shows up as a decode error only.
func TestTelegramMigrationOn32Bit(t *testing.T) {
	t.Parallel()

	// decode is the library's response handling with an int as wide as on ARMv7.
	decode := func(body string) error {
		var r struct {
			Parameters struct {
				RetryAfter      int32 `json:"retry_after"`
				MigrateToChatID int32 `json:"migrate_to_chat_id"`
			} `json:"parameters"`
		}

		return fmt.Errorf("error decode response body for method %s, %s, %w", "sendMessage", body, json.Unmarshal([]byte(body), &r))
	}

	upgraded := decode(`{"ok":false,"error_code":400,"parameters":{"migrate_to_chat_id":-1001234567890}}`)

	if id, ok := telegramMigratedTo(upgraded); !ok || id != -1001234567890 {
		t.Errorf("telegramMigratedTo(%v) = %v, %v; want -1001234567890", upgraded, id, ok)
	}

	if err := markTelegramPermanent(upgraded); !isPermanentSendErr(err) {
		t.Error("the old chat ID is dead, so retrying it is pointless")
	}

	other := decode(`{"ok":false,"error_code":429,"parameters":{"retry_after":-1001234567890}}`)

	if id, ok := telegramMigratedTo(other); ok {
		t.Errorf("telegramMigratedTo(%v) = %v, want no migration", other, id)
	}
}
