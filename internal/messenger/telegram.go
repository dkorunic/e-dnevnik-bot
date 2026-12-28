// SPDX-FileCopyrightText: 2022 Dinko Korunic
// SPDX-License-Identifier: MIT

package messenger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/dkorunic/e-dnevnik-bot/internal/config"
	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
	"github.com/dkorunic/e-dnevnik-bot/internal/version"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/ratelimit"
)

const (
	TelegramAPILimit = 20 // 20 API req/min per user
	TelegramWindow   = 1 * time.Minute
	TelegramMinDelay = TelegramWindow / TelegramAPILimit
	TelegramQueue    = "telegram-queue"
)

var (
	ErrTelegramSession        = errors.New("error creating Telegram session")
	ErrTelegramEmptyAPIKey    = errors.New("empty Telegram API key")
	ErrTelegramEmptyUserIDs   = errors.New("empty list of Telegram Chat IDs")
	ErrTelegramInvalidChatID  = errors.New("invalid Telegram Chat ID")
	ErrTelegramSendingMessage = errors.New("error sending Telegram message")

	TelegramQueueName = []byte(TelegramQueue)
	telegramCli       *bot.Bot
	telegramCreds     credGuard  // credentials telegramCli was built from
	telegramMu        sync.Mutex // guards telegramCli and telegramCreds
	TelegramVersion   = version.ReadVersion("github.com/go-telegram/bot")

	telegramMigratedIDsMu sync.Mutex            // guards telegramMigratedIDs
	telegramMigratedIDs   = map[string]string{} // supergroup remaps seen this process: old chat ID -> new chat ID
)

// TelegramConfig holds the per-messenger settings for the Telegram backend.
type TelegramConfig struct {
	Token   string
	ChatIDs []string
	Retries uint
}

// Telegram resends queued failures, then delivers ch to the configured chat
// IDs. On init failure it drains ch to the queue rather than lose flagged
// events.
func Telegram(ctx context.Context, eDB *sqlitedb.Edb, ch <-chan msgtypes.Message, cfg TelegramConfig) (err error) {
	// Panic guard; stays nil on the resend path (see recoverMessenger).
	var inflight *msgtypes.Message

	defer func() {
		if r := recover(); r != nil {
			err = recoverMessenger(ctx, eDB, TelegramQueueName, ch, r, inflight)
		}
	}()

	if cfg.Token == "" {
		queueUndelivered(ctx, eDB, TelegramQueueName, ch)

		return fmt.Errorf("%w", ErrTelegramEmptyAPIKey)
	}

	if len(cfg.ChatIDs) == 0 {
		queueUndelivered(ctx, eDB, TelegramQueueName, ch)

		return fmt.Errorf("%w", ErrTelegramEmptyUserIDs)
	}

	err = telegramInit(cfg.Token)
	if err != nil {
		// bot.New makes a network getMe call, so this is reachable on transient
		// failures. Already dedup-flagged: queue them or lose them forever.
		queueUndelivered(ctx, eDB, TelegramQueueName, ch)

		return err
	}

	logger.Debug().Msgf("Started Telegram messenger (%v)", TelegramVersion)

	rl := ratelimit.New(TelegramAPILimit, ratelimit.Per(TelegramWindow))

	var cs cycleSender

	resendQueued(ctx, eDB, TelegramQueueName, func(m msgtypes.Message) {
		cs.send(ctx, eDB, TelegramQueueName, m, func() bool {
			return processTelegram(ctx, eDB, m, cfg.ChatIDs, rl, cfg.Retries)
		})
	})

	// Drain fully; processTelegram durably queues on cancelled ctx, losing nothing.
	for g := range ch {
		inflight = &g
		cs.send(ctx, eDB, TelegramQueueName, g, func() bool {
			return processTelegram(ctx, eDB, g, cfg.ChatIDs, rl, cfg.Retries)
		})
		inflight = nil
	}

	return sendFailureErr(eDB, TelegramQueueName)
}

// markTelegramPermanent stops retry-go on Forbidden, BadRequest, Conflict and
// MigrateError — a migrated chat's old ID is dead.
// TooManyRequests and network errors stay transient, unless the former asks for
// more than maxRateLimitWait: that ends the retries and leaves it to the queue.
//
// Unauthorized and NotFound are config errors: the token is bad for every
// chat, so the retry loop stops but the alert is queued, not dropped, until the
// token is fixed and the bot restarted.
func markTelegramPermanent(err error) error {
	if err == nil {
		return nil
	}

	if rateLimitWait(err) > maxRateLimitWait {
		return retry.Unrecoverable(err)
	}

	// errors.As survives wrapping by future library versions.
	var tmr *bot.TooManyRequestsError
	if errors.As(err, &tmr) || errors.Is(err, bot.ErrorTooManyRequests) {
		return err
	}

	// 404 is the whole request, not a chat: Telegram answers it when the
	// token in the URL path is malformed (a missing chat is a 400).
	if errors.Is(err, bot.ErrorUnauthorized) || errors.Is(err, bot.ErrorNotFound) {
		return markConfigErr(err)
	}

	if _, migrated := telegramMigratedTo(err); migrated ||
		errors.Is(err, bot.ErrorForbidden) ||
		errors.Is(err, bot.ErrorBadRequest) ||
		errors.Is(err, bot.ErrorConflict) {
		// Inner sentinel survives retry.Do's marker stripping.
		return retry.Unrecoverable(permanentError{err})
	}

	return err
}

// telegramMigratedTo returns the supergroup ID a chat was upgraded to. The
// library decodes it into an int, which no such ID fits on a 32-bit build: there
// it is found only in the decode error.
func telegramMigratedTo(err error) (int64, bool) {
	if mig, ok := errors.AsType[*bot.MigrateError](err); ok {
		return int64(mig.MigrateToChatID), true
	}

	ute, ok := errors.AsType[*json.UnmarshalTypeError](err)
	if !ok || !strings.HasSuffix(ute.Field, "migrate_to_chat_id") {
		return 0, false
	}

	id, err := strconv.ParseInt(strings.TrimPrefix(ute.Value, "number "), 10, 64)

	return id, err == nil
}

// processTelegram sends g as HTML to each chat ID, re-queueing on partial or
// total failure.
func processTelegram(ctx context.Context, eDB *sqlitedb.Edb, g msgtypes.Message, chatIDs []string, rl ratelimit.Limiter, retries uint) bool {
	// Trim before formatting, so <b>/<pre> stay balanced.
	m := truncateHTMLBody(g.Username, g.Subject, g.Code, g.Descriptions, g.Fields, TelegramMaxMessageChars)

	run := newRecipientRun(g)

	for _, origID := range chatIDs {
		if run.skipped(origID) {
			continue
		}

		// Follow migrations seen in earlier cycles. Bookkeeping stays on
		// origID so retries dedupe correctly.
		u := origID

		telegramMigratedIDsMu.Lock()
		if newID, ok := telegramMigratedIDs[origID]; ok {
			u = newID
		}
		telegramMigratedIDsMu.Unlock()

		uu, err := strconv.ParseInt(u, 10, 64)
		if err != nil {
			// Never becomes valid: drop loudly rather than skip silently.
			logger.Error().Msgf("%v: permanently dropping recipient %q: %v", ErrTelegramInvalidChatID, u, err)

			run.poison(origID)

			continue
		}

		msg := bot.SendMessageParams{
			ChatID:    uu,
			Text:      m,
			ParseMode: models.ParseModeHTML,
		}

		// Shutdown must not wait out a token: interrupt and requeue.
		if !takeCtx(ctx, rl) {
			run.interrupt()

			break
		}

		err = sendTelegramMsg(ctx, &msg, retries)
		if err != nil {
			if id, ok := telegramMigratedTo(err); ok {
				// Upgraded to a supergroup: remap, persist the new ID, and
				// deliver there now.
				newID := strconv.FormatInt(id, 10)

				logger.Warn().Msgf("Telegram: chat %v was migrated to supergroup %v — remapping and updating configuration",
					u, newID)

				telegramMigratedIDsMu.Lock()
				telegramMigratedIDs[origID] = newID
				telegramMigratedIDsMu.Unlock()

				telegramPersistChatID(ctx, origID, newID)

				msg.ChatID = id
				u = newID
				err = sendTelegramMsg(ctx, &msg, retries)
			}
		}

		// Both IDs once remapped: after a restart the persisted config lists
		// only the new one, and a requeued message that remembered only the
		// old ID would reach the supergroup twice.
		ids := []string{origID}
		if u != origID {
			ids = append(ids, u)
		}

		if err != nil {
			if isPermanentSendErr(err) {
				// Blocked bot or deleted chat: drop, don't requeue.
				logger.Error().Msgf("%v: permanently dropping recipient %q: %v", ErrTelegramSendingMessage, u, err)

				run.poison(ids...)

				continue
			}

			logger.Error().Msgf("%v: %v", ErrTelegramSendingMessage, err)

			// Bad for every recipient: stop, and let the cycle queue the rest.
			if run.failed(err) {
				break
			}

			continue
		}

		run.delivered(ids...)
	}

	return run.finish(ctx, eDB, TelegramQueueName, g)
}

// sendTelegramMsg delivers msg under the per-recipient retry budget, marking
// permanent failures for the caller to poison-drop or remap.
func sendTelegramMsg(ctx context.Context, msg *bot.SendMessageParams, retries uint) error {
	return retry.New(
		retry.Attempts(retries),
		retry.Context(ctx),
		retry.Delay(TelegramMinDelay),
		retry.DelayType(retryDelay),
	).Do(
		func() error {
			_, err := telegramCli.SendMessage(ctx, msg)

			return markTelegramPermanent(err)
		},
	)
}

// telegramPersistChatID rewrites a migrated chat ID so the remap survives a
// restart. Best effort — the in-process remap holds regardless, and a failure
// only costs a manual edit.
func telegramPersistChatID(ctx context.Context, oldID, newID string) {
	confFile, ok := ctx.Value(ConfFileKey).(string)
	if !ok {
		return
	}

	who := fmt.Sprintf("Telegram chat ID remap %v -> %v", oldID, newID)

	written := rewriteConfig(confFile, who, func(cfg *config.TomlConfig) bool {
		found := false

		for i, id := range cfg.Telegram.ChatIDs {
			if id == oldID {
				cfg.Telegram.ChatIDs[i] = newID
				found = true
			}
		}

		return found
	})
	if written {
		logger.Info().Msgf("Telegram: persisted chat ID remap %v -> %v to %q", oldID, newID, confFile)
	}
}

// telegramInit lazily builds the shared client, rebuilding on a token change
// (see credGuard). bot.New validates the token over the network, so an
// unchanged token must not reach it.
//
// No Start(): its getUpdates long-poll only receives, which a send-only bot
// never consumes.
func telegramInit(apiKey string) error {
	telegramMu.Lock()
	defer telegramMu.Unlock()

	if telegramCli != nil && !telegramCreds.changed(apiKey) {
		return nil
	}

	logger.Debug().Msg("Initializing Telegram client")

	// Build locally, then publish: assigning directly would nil a working
	// client whenever the getMe below fails.
	cli, err := bot.New(apiKey)
	if err != nil {
		logger.Error().Msgf("%v: %v", ErrTelegramSession, err)

		return err
	}

	telegramCli = cli
	telegramCreds.record(apiKey)

	return nil
}
