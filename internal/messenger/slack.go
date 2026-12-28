// SPDX-FileCopyrightText: 2022 Dinko Korunic
// SPDX-License-Identifier: MIT

package messenger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/dkorunic/e-dnevnik-bot/internal/format"
	"github.com/dkorunic/e-dnevnik-bot/internal/logger"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
	"github.com/dkorunic/e-dnevnik-bot/internal/version"
	"github.com/slack-go/slack"
	"go.uber.org/ratelimit"
)

const (
	SlackAPILimit = 20 // typically 20 req/min per user
	SlackWindow   = 1 * time.Minute
	SlackMinDelay = SlackWindow / SlackAPILimit
	SlackQueue    = "slack-queue"
	SlackTimeout  = 30 * time.Second
)

var (
	ErrSlackEmptyAPIKey    = errors.New("empty Slack API key")
	ErrSlackEmptyUserIDs   = errors.New("empty list of Slack Chat IDs")
	ErrSlackSendingMessage = errors.New("error sending Slack message")

	SlackQueueName = []byte(SlackQueue)
	slackCli       slackPoster
	slackCreds     credGuard  // credentials slackCli was built from
	slackMu        sync.Mutex // guards slackCli and slackCreds
	SlackVersion   = version.ReadVersion("github.com/slack-go/slack")
)

// slackPoster is the slice of *slack.Client the send path uses, so tests can
// drive permanent-vs-transient outcomes without a workspace.
type slackPoster interface {
	PostMessageContext(ctx context.Context, channelID string, options ...slack.MsgOption) (string, string, error)
}

// SlackConfig holds the per-messenger settings for the Slack backend.
type SlackConfig struct {
	Token   string
	ChatIDs []string
	Retries uint
}

// Slack resends queued failures, then delivers ch to the configured chat IDs.
// On init failure it drains ch to the queue rather than lose flagged events.
func Slack(ctx context.Context, eDB *sqlitedb.Edb, ch <-chan msgtypes.Message, cfg SlackConfig) (err error) {
	// Panic guard; stays nil on the resend path (see recoverMessenger).
	var inflight *msgtypes.Message

	defer func() {
		if r := recover(); r != nil {
			err = recoverMessenger(ctx, eDB, SlackQueueName, ch, r, inflight)
		}
	}()

	if cfg.Token == "" {
		queueUndelivered(ctx, eDB, SlackQueueName, ch)

		return fmt.Errorf("%w", ErrSlackEmptyAPIKey)
	}

	if len(cfg.ChatIDs) == 0 {
		queueUndelivered(ctx, eDB, SlackQueueName, ch)

		return fmt.Errorf("%w", ErrSlackEmptyUserIDs)
	}

	if err := slackInit(cfg.Token); err != nil {
		// Already dedup-flagged: queue them or lose them forever.
		queueUndelivered(ctx, eDB, SlackQueueName, ch)

		return err
	}

	logger.Debug().Msgf("Started Slack messenger (%v)", SlackVersion)

	rl := ratelimit.New(SlackAPILimit, ratelimit.Per(SlackWindow))

	var cs cycleSender

	resendQueued(ctx, eDB, SlackQueueName, func(m msgtypes.Message) {
		cs.send(ctx, eDB, SlackQueueName, m, func() bool {
			return processSlack(ctx, eDB, m, cfg.ChatIDs, rl, cfg.Retries)
		})
	})

	// Drain fully; processSlack durably queues on cancelled ctx, losing nothing.
	for g := range ch {
		inflight = &g
		cs.send(ctx, eDB, SlackQueueName, g, func() bool {
			return processSlack(ctx, eDB, g, cfg.ChatIDs, rl, cfg.Retries)
		})
		inflight = nil
	}

	return sendFailureErr(eDB, SlackQueueName)
}

// slackTransientErrors are API-level "ok":false codes Slack documents as
// server-side and worth retrying.
var slackTransientErrors = []string{"internal_error", "fatal_error", "service_unavailable", "request_timeout", "ratelimited"}

// slackChannelErrors condemn one channel or one message and nothing else, so
// that recipient is poison-dropped.
var slackChannelErrors = []string{
	"channel_not_found", "not_in_channel", "is_archived", "msg_too_long", "no_text",
	"invalid_blocks", "cannot_reply_to_message",
	"restricted_action_read_only_channel", "restricted_action_thread_only_channel",
	"restricted_action_non_threadable_channel",
}

// slackAuthErrors are token-wide: every channel fails alike, so they are config
// errors and stop the cycle (see cycleSender).
var slackAuthErrors = []string{
	"invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive",
	"missing_scope", "not_allowed_token_type", "no_permission", "team_access_not_granted",
	// A workspace preference barring the token from posting anywhere; the
	// per-channel restrictions have their own codes in slackChannelErrors.
	"restricted_action",
}

// markSlackPermanent classifies an error by how far it reaches:
//   - transient (network, 5xx, 429, slackTransientErrors): retried, unless a 429
//     asks for more than maxRateLimitWait, which leaves it to the queue;
//   - one channel (slackChannelErrors): poison-dropped;
//   - every channel (slackAuthErrors, HTTP 401/403): a config error, queued, stops
//     the cycle;
//   - anything else, other HTTP 4xx included: retrying is pointless, but its reach is unknown, so that
//     recipient alone is requeued and the loop moves on. Treating an unknown
//     per-channel code as token-wide would block every channel for 30 days;
//     treating it as permanent would drop the alert.
//
// SlackErrorResponse is matched by value: SlackResponse.Err returns it that
// way, so a pointer match never fires and every API error read as transient.
func markSlackPermanent(err error) error {
	if err == nil {
		return nil
	}

	if rateLimitWait(err) > maxRateLimitWait {
		return retry.Unrecoverable(err)
	}

	if sce, ok := errors.AsType[slack.StatusCodeError](err); ok {
		// Slack reports auth inside a 200; an HTTP 401/403 comes from the
		// edge or a proxy, and is token-wide all the same.
		if sce.Code == http.StatusUnauthorized || sce.Code == http.StatusForbidden {
			return markConfigErr(err)
		}

		// Channel errors arrive in a 200 too, so this 4xx says nothing about the
		// channel: unknown reach, like the default below.
		if isPermanentHTTPStatus(sce.Code) {
			return retry.Unrecoverable(err)
		}
	}

	if ser, ok := errors.AsType[slack.SlackErrorResponse](err); ok {
		switch {
		case slices.Contains(slackTransientErrors, ser.Err):
			return err
		case slices.Contains(slackChannelErrors, ser.Err):
			// Inner sentinel survives retry.Do's marker stripping.
			return retry.Unrecoverable(permanentError{err})
		case slices.Contains(slackAuthErrors, ser.Err):
			return markConfigErr(err)
		default:
			// Neither marker: run.failed requeues this recipient only.
			return retry.Unrecoverable(err)
		}
	}

	return err
}

// slackMessageText renders g within Slack's text cap. Pairs are dropped before
// rendering rather than cut after: the fence and the &-entities Slack requires
// survive only an untouched string (see truncateRendered).
func slackMessageText(g msgtypes.Message) string {
	return truncateRendered(format.MarkupMsg, g.Username, g.Subject, g.Code, g.Descriptions, g.Fields, SlackMaxMessageChars)
}

func processSlack(ctx context.Context, eDB *sqlitedb.Edb, g msgtypes.Message, chatIDs []string, rl ratelimit.Limiter, retries uint) bool {
	m := slackMessageText(g)

	run := newRecipientRun(g)

	for _, u := range chatIDs {
		if run.skipped(u) {
			continue
		}

		// Shutdown must not wait out a token: interrupt and requeue.
		if !takeCtx(ctx, rl) {
			run.interrupt()

			break
		}

		err := retry.New(
			retry.Attempts(retries),
			retry.Context(ctx),
			retry.Delay(SlackMinDelay),
			retry.DelayType(retryDelay),
		).Do(
			func() error {
				_, _, err := slackCli.PostMessageContext(ctx,
					u,
					slack.MsgOptionText(m, false),
					slack.MsgOptionAsUser(true),
				)

				return markSlackPermanent(err)
			},
		)
		if err != nil {
			if isPermanentSendErr(err) {
				// channel_not_found, not_in_channel: drop, don't requeue.
				logger.Error().Msgf("%v: permanently dropping recipient %q: %v", ErrSlackSendingMessage, u, err)

				run.poison(u)

				continue
			}

			logger.Error().Msgf("%v: %v", ErrSlackSendingMessage, err)

			// Bad for every recipient: stop, and let the cycle queue the rest.
			if run.failed(err) {
				break
			}

			continue
		}

		run.delivered(u)
	}

	return run.finish(ctx, eDB, SlackQueueName, g)
}

// newSlackClient bounds every request: slack.New's default client has no timeout
// and the send context only ends on shutdown, so a server that never answers
// would stall the poll loop for good.
func newSlackClient(token string, timeout time.Duration, opts ...slack.Option) *slack.Client {
	return slack.New(token, append(opts, slack.OptionHTTPClient(&http.Client{Timeout: timeout}))...)
}

// slackInit lazily builds the shared client, rebuilding on a token change.
func slackInit(token string) error {
	slackMu.Lock()
	defer slackMu.Unlock()

	if slackCli != nil && !slackCreds.changed(token) {
		return nil
	}

	logger.Debug().Msg("Initializing Slack client")

	slackCli = newSlackClient(token, SlackTimeout)
	slackCreds.record(token)

	return nil
}
