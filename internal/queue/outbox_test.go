// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package queue

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dkorunic/e-dnevnik-bot/internal/codec"
	"github.com/dkorunic/e-dnevnik-bot/internal/msgtypes"
	"github.com/dkorunic/e-dnevnik-bot/internal/sqlitedb"
)

// TestOutboxRowIsAnOutboxQueueRow: the row CheckAndFlagOutbox writes must land
// under the outbox prefix and carry QueuedAt, or FetchOutbox never finds it and
// MaxQueueAge never ages it out of the queue it is recovered into.
func TestOutboxRowIsAnOutboxQueueRow(t *testing.T) {
	t.Parallel()

	key, val, err := OutboxRow(msgtypes.Message{Username: "u", Subject: "s"})
	if err != nil {
		t.Fatalf("OutboxRow() = %v", err)
	}

	if !bytes.HasPrefix(key, append(bytes.Clone(OutboxKey), rowKeySep)) {
		t.Errorf("key %q is not under the outbox prefix", key)
	}

	msgs, err := codec.DecodeMsgs(val)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("decode = %+v, %v", msgs, err)
	}

	if msgs[0].Subject != "s" || msgs[0].QueuedAt.IsZero() {
		t.Errorf("row = %+v, want the message stamped with QueuedAt", msgs[0])
	}

	// An already-stamped message keeps its first-failure time.
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	_, val, err = OutboxRow(msgtypes.Message{QueuedAt: first})
	if err != nil {
		t.Fatalf("OutboxRow() = %v", err)
	}

	if msgs, _ := codec.DecodeMsgs(val); !msgs[0].QueuedAt.Equal(first) {
		t.Errorf("QueuedAt = %v, want %v", msgs[0].QueuedAt, first)
	}
}

// TestClearOutboxRemovesOnlyTheOutbox: a cycle's end must not touch the resend
// queues sharing the table.
func TestClearOutboxRemovesOnlyTheOutbox(t *testing.T) {
	t.Parallel()

	eDB := newShutdownTestDB(t)
	mailQueue := []byte("mail-queue")

	for range 2 {
		if err := StoreOutbox(t.Context(), eDB, msgtypes.Message{Subject: "o"}); err != nil {
			t.Fatalf("StoreOutbox() = %v", err)
		}
	}

	if err := StoreFailedMsgs(t.Context(), eDB, mailQueue, msgtypes.Message{Subject: "m"}); err != nil {
		t.Fatalf("StoreFailedMsgs() = %v", err)
	}

	ClearOutbox(t.Context(), eDB)

	if got := FetchOutbox(t.Context(), eDB); len(got) != 0 {
		t.Errorf("outbox = %+v after ClearOutbox, want empty", got)
	}

	if got := FetchFailedMsgs(t.Context(), eDB, mailQueue); len(got) != 1 {
		t.Errorf("mail queue = %+v, want its row untouched", got)
	}
}

// TestClearOutboxKeepsRowsAfterAFailedQueueWrite: when a queue write failed this
// cycle the outbox row may be the alert's last copy.
func TestClearOutboxKeepsRowsAfterAFailedQueueWrite(t *testing.T) {
	t.Parallel()

	eDB := newShutdownTestDB(t)

	if err := StoreOutbox(t.Context(), eDB, msgtypes.Message{Subject: "o"}); err != nil {
		t.Fatalf("StoreOutbox() = %v", err)
	}

	recordStoreFailure(eDB, []byte("mail-queue"))
	t.Cleanup(func() { ForgetStoreFailures(eDB) })

	ClearOutbox(t.Context(), eDB)

	if got := FetchOutbox(t.Context(), eDB); len(got) != 1 {
		t.Errorf("outbox = %+v, want the row kept", got)
	}
}

// TestClearOutboxSurvivesShutdown: the SIGTERM path finishes its cycle too, and
// a row left behind alerts everyone again on the next start.
func TestClearOutboxSurvivesShutdown(t *testing.T) {
	t.Parallel()

	eDB := newShutdownTestDB(t)

	if err := StoreOutbox(t.Context(), eDB, msgtypes.Message{Subject: "o"}); err != nil {
		t.Fatalf("StoreOutbox() = %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ClearOutbox(ctx, eDB)

	if got := FetchOutbox(t.Context(), eDB); len(got) != 0 {
		t.Errorf("outbox = %+v after a cancelled ClearOutbox, want empty", got)
	}
}

// TestFetchOutboxReadFailureKeepsTheOutbox: nothing was recovered from a failed
// read, so it must count as a failed queue write and hold ClearOutbox off.
func TestFetchOutboxReadFailureKeepsTheOutbox(t *testing.T) {
	t.Parallel()

	eDB, err := sqlitedb.New(t.Context(), filepath.Join(t.TempDir(), "closed.db.sqlite"))
	if err != nil {
		t.Fatalf("sqlitedb.New() = %v", err)
	}

	t.Cleanup(func() { ForgetStoreFailures(eDB) })

	_ = eDB.Close()

	if got := FetchOutbox(t.Context(), eDB); len(got) != 0 {
		t.Errorf("FetchOutbox on a closed database = %+v", got)
	}

	if !anyStoreFailure(eDB) {
		t.Error("a failed outbox read was not recorded; ClearOutbox would drop rows nobody recovered")
	}
}
