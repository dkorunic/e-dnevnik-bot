// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package sqlitedb

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// cutCtx is cancelled at its n-th inspection, which puts a shutdown at any point
// where database/sql or the driver looks, right after a statement completed
// included. The pause lets the driver's watcher goroutine notice.
type cutCtx struct {
	context.Context //nolint:containedctx // it is one

	cancel context.CancelFunc
	left   atomic.Int64
}

func newCutCtx(t *testing.T, n int64) *cutCtx {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	c := &cutCtx{Context: ctx, cancel: cancel}
	c.left.Store(n)

	return c
}

func (c *cutCtx) look() {
	if c.left.Add(-1) == 0 {
		c.cancel()
		time.Sleep(time.Millisecond)
	}
}

func (c *cutCtx) Done() <-chan struct{} {
	c.look()

	return c.Context.Done()
}

func (c *cutCtx) Err() error {
	c.look()

	return c.Context.Err()
}

// A shutdown can land anywhere in a write. Wherever it does, an error has to
// mean nothing changed: dedup re-scrapes an event on that promise, so an error
// from a commit that went through dropped the alert for good.
func TestWriteErrorMeansNothingChanged(t *testing.T) {
	t.Parallel()

	row := []byte("row")

	tests := []struct {
		name    string
		write   func(ctx context.Context, eDB *Edb, key []byte) error
		deletes bool
	}{
		{name: "CheckAndFlagOutbox", write: func(ctx context.Context, eDB *Edb, key []byte) error {
			_, err := eDB.CheckAndFlagOutbox(ctx, "u", string(key), nil, func() ([]byte, []byte, error) {
				return key, row, nil
			})

			return err
		}},
		{name: "FetchAndStore", write: func(ctx context.Context, eDB *Edb, key []byte) error {
			return eDB.FetchAndStore(ctx, key, func([]byte) ([]byte, error) { return row, nil })
		}},
		{name: "Put", write: func(ctx context.Context, eDB *Edb, key []byte) error {
			return eDB.Put(ctx, key, row)
		}},
		{name: "Delete", deletes: true, write: func(ctx context.Context, eDB *Edb, key []byte) error {
			if err := eDB.Put(context.WithoutCancel(ctx), key, row); err != nil {
				return err
			}

			return eDB.Delete(ctx, key)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			eDB := newTestDB(t, tt.name)

			for n := int64(1); ; n++ {
				ctx := newCutCtx(t, n)
				key := fmt.Appendf(nil, "key-%d", n)

				err := tt.write(ctx, eDB, key)
				changed := (getValue(t, eDB, key) != nil) != tt.deletes

				if changed != (err == nil) {
					t.Errorf("shutdown at inspection %d: changed = %v, but err = %v", n, changed, err)
				}

				// Never reached n: every inspection has had its turn.
				if ctx.left.Load() > 0 {
					return
				}
			}
		})
	}
}

// Once a write has started ctx no longer stops it, so waiting for another writer
// has to happen in the pool, where ctx still counts, and not inside SQLite.
func TestShutdownDoesNotWaitForAnotherWriter(t *testing.T) {
	t.Parallel()

	eDB := newTestDB(t, "wait")

	holding, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)

	go func() {
		held <- eDB.FetchAndStore(t.Context(), []byte("held"), func([]byte) ([]byte, error) {
			close(holding)
			<-release

			return []byte("v"), nil
		})
	}()

	<-holding

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := eDB.CheckAndFlagTTL(ctx, "u", "s", []string{"x"})
	waited := time.Since(start)

	close(release)

	if !errors.Is(err, context.DeadlineExceeded) || waited > 2*time.Second {
		t.Errorf("CheckAndFlagTTL() = %v after %v, want the context's error at once", err, waited)
	}

	if err := <-held; err != nil {
		t.Errorf("FetchAndStore() = %v, want nil", err)
	}
}
