// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package messenger

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/queue"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
	"github.com/go-telegram/bot"
	"github.com/slack-go/slack"
	"go.uber.org/ratelimit"
)

// limitedServer answers its first `limited` calls with a 429 asking to wait.
type limitedServer struct {
	limited int
	wait    time.Duration
	calls   int
}

func (s *limitedServer) isLimited() bool {
	s.calls++

	return s.calls <= s.limited
}

// PostMessageContext makes it a Slack client.
func (s *limitedServer) PostMessageContext(context.Context, string, ...slack.MsgOption) (string, string, error) {
	if s.isLimited() {
		return "", "", &slack.RateLimitedError{RetryAfter: s.wait}
	}

	return "", "", nil
}

// Do makes it the HTTP client under a Telegram one.
func (s *limitedServer) Do(*http.Request) (*http.Response, error) {
	body := `{"ok":true,"result":{"message_id":1}}`
	if s.isLimited() {
		body = fmt.Sprintf(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":%d}}`,
			int(s.wait.Seconds()))
	}

	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// A 429 says how long to stay away. Retrying sooner only spends the attempts, and
// sitting out a long one would hold up the poll cycle, so past a limit the message
// waits in the queue and the rest of the cycle with it.
// Not parallel: swaps the package-level clients.
func TestRateLimitWaitIsHonoured(t *testing.T) {
	g := msgtypes.Message{Username: "u", Subject: "s", Descriptions: []string{"D"}, Fields: []string{"A"}}

	messengers := []struct {
		name    string
		queue   []byte
		process func(t *testing.T, eDB *sqlitedb.Edb, srv *limitedServer) bool
	}{
		{"slack", SlackQueueName, func(t *testing.T, eDB *sqlitedb.Edb, srv *limitedServer) bool {
			t.Helper()

			orig := slackCli
			slackCli = srv

			defer func() { slackCli = orig }()

			return processSlack(t.Context(), eDB, g, []string{"C00000001"}, ratelimit.NewUnlimited(), 3)
		}},
		{"telegram", TelegramQueueName, func(t *testing.T, eDB *sqlitedb.Edb, srv *limitedServer) bool {
			t.Helper()

			cli, err := bot.New("test-token", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, srv))
			if err != nil {
				t.Fatalf("bot.New() failed: %v", err)
			}

			orig := telegramCli
			telegramCli = cli

			defer func() { telegramCli = orig }()

			return processTelegram(t.Context(), eDB, g, []string{"123456789"}, ratelimit.NewUnlimited(), 3)
		}},
	}

	tests := []struct {
		name     string
		srv      limitedServer
		minWait  time.Duration
		maxWait  time.Duration
		calls    int
		queued   int
		stopping bool
	}{
		{"short wait is sat out", limitedServer{limited: 1, wait: 30 * time.Second}, 30 * time.Second, time.Minute, 2, 0, false},
		{"long wait is left to the queue", limitedServer{limited: 1, wait: time.Hour}, 0, time.Second, 1, 1, true},
		{"still limited after every wait", limitedServer{limited: 3, wait: 30 * time.Second}, time.Minute, 2 * time.Minute, 3, 1, true},
	}

	for _, m := range messengers {
		for _, tt := range tests {
			t.Run(m.name+" "+tt.name, func(t *testing.T) {
				eDB, err := sqlitedb.New(t.Context(), filepath.Join(t.TempDir(), "limited.db.sqlite"))
				if err != nil {
					t.Fatalf("sqlitedb.New() failed: %v", err)
				}

				defer eDB.Close() //nolint:errcheck

				srv := tt.srv

				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					stopping := m.process(t, eDB, &srv)

					if waited := time.Since(start); waited < tt.minWait || waited > tt.maxWait {
						t.Errorf("waited %v, want between %v and %v", waited, tt.minWait, tt.maxWait)
					}

					if srv.calls != tt.calls || stopping != tt.stopping {
						t.Errorf("calls = %d, stops the cycle = %v; want %d, %v", srv.calls, stopping, tt.calls, tt.stopping)
					}

					// Inside the bubble, whose clock dated the row: outside it has expired.
					if got := len(queue.FetchFailedMsgs(t.Context(), eDB, m.queue)); got != tt.queued {
						t.Errorf("%d messages queued, want %d", got, tt.queued)
					}
				})
			})
		}
	}
}
