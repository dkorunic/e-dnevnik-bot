// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package messenger

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/dkorunic/e-dnevnik-bot/internal/config"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/queue"
)

// webhookFeed returns a closed channel holding msgs, as msgSend hands them over.
func webhookFeed(msgs ...msgtypes.Message) <-chan msgtypes.Message {
	ch := make(chan msgtypes.Message, len(msgs))
	for _, m := range msgs {
		ch <- m
	}

	close(ch)

	return ch
}

// TestWebhookEntryResendsThenDelivers: a queued row is replayed and dropped
// once delivered, the live message goes out, and a clean cycle returns nil.
func TestWebhookEntryResendsThenDelivers(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	srv := statusServer(t, http.StatusOK, &hits)
	eDB := webhookDB(t)

	if err := queue.StoreFailedMsgs(context.Background(), eDB, WebhookQueueName, webhookMsg()); err != nil {
		t.Fatalf("StoreFailedMsgs() = %v", err)
	}

	err := Webhook(context.Background(), eDB, webhookFeed(webhookMsg()), WebhookConfig{
		Retries: 1,
		Hooks:   []config.Webhook{{URL: srv.URL}},
	})
	if err != nil {
		t.Fatalf("Webhook() = %v, want nil", err)
	}

	if got := hits.Load(); got != 2 {
		t.Errorf("endpoint hit %d times, want 2 (one resend, one live)", got)
	}

	if q := queue.FetchFailedMsgs(context.Background(), eDB, WebhookQueueName); len(q) != 0 {
		t.Errorf("queue = %+v after delivery, want empty", q)
	}
}

// TestWebhookEntryReportsAndQueuesAFailure: an undelivered message is queued and
// the entry point says so, which is how -t and one-shot runs exit non-zero.
func TestWebhookEntryReportsAndQueuesAFailure(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	srv := statusServer(t, http.StatusUnauthorized, &hits)
	eDB := webhookDB(t)

	t.Cleanup(func() { ForgetSendFailures(eDB) })

	err := Webhook(context.Background(), eDB, webhookFeed(webhookMsg()), WebhookConfig{
		Retries: 1,
		Hooks:   []config.Webhook{{URL: srv.URL}},
	})
	if !errors.Is(err, ErrSendFailed) {
		t.Errorf("Webhook() = %v, want ErrSendFailed", err)
	}

	if q := queue.FetchFailedMsgs(context.Background(), eDB, WebhookQueueName); len(q) != 1 {
		t.Errorf("queue = %+v, want the message kept for the next cycle", q)
	}
}

// TestWebhookEntryWithoutHooksQueues: no endpoint is a misconfiguration, which
// must keep flagged alerts rather than drop them.
func TestWebhookEntryWithoutHooksQueues(t *testing.T) {
	t.Parallel()

	eDB := webhookDB(t)

	err := Webhook(context.Background(), eDB, webhookFeed(webhookMsg()), WebhookConfig{Retries: 1})
	if !errors.Is(err, ErrWebhookEmptyURLs) {
		t.Errorf("Webhook() = %v, want ErrWebhookEmptyURLs", err)
	}

	if q := queue.FetchFailedMsgs(context.Background(), eDB, WebhookQueueName); len(q) != 1 {
		t.Errorf("queue = %+v, want the message queued", q)
	}
}
