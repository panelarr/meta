// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/panelarr/meta/internal/store/db"
)

// ErrNotActive is returned when an entry to merge isn't active.
var ErrNotActive = errors.New("the entry isn't active")

// ErrBusy is returned when something else kept writing the entries for as
// long as a merge waits.
var ErrBusy = errors.New("the entries are being changed by something else; try again later")

// MergeEntries makes two entries one, as a curator decided: every record
// of from moves to into, even one of a provider into already has (the
// providers kept them apart, the curator says they are the same work), and
// from is retired behind a redirect, so its ID and its records' IDs keep
// resolving. Field locks carry over unless into has its own.
func (w *Writer) MergeEntries(ctx context.Context, from, into uuid.UUID, reason string) (Result, error) {
	return w.MergeGroup(ctx, []uuid.UUID{from, into}, reason, func(context.Context, db.DBTX) (uuid.UUID, error) { return into, nil })
}

// MergeGroup is MergeEntries for several entries that become one: either
// all of them do or none.
//
// decide runs in the merge's transaction once the entries, their provider
// records and their duplicate pairs are locked: what it reads there can't
// change before the merge is done. It returns the entry that stays, or an
// error to merge nothing, and may write, to record the decision together
// with the merge. It runs again when the merge has to start over.
//
// The entries, records and pairs are locked without waiting, and deciding and
// merging wait at most 250 ms for any other row: the merge then lets go of
// everything and tries again, for up to Options.MergeWait, before returning
// ErrBusy. A deadlock with a sync is still possible, though unlikely.
// PostgreSQL looks for one once the sync has waited for a second, so a merge
// that has run for about 0.8 s when it has to wait for a person or tag the
// sync holds can still be waiting then, and the sync is ended. Cancelling ctx
// stops the waiting, not a merge that has begun.
func (w *Writer) MergeGroup(ctx context.Context, ids []uuid.UUID, reason string, decide func(ctx context.Context, tx db.DBTX) (into uuid.UUID, err error)) (Result, error) {
	giveUp := time.Now().Add(w.opts.MergeWait)
	for {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		res, err := w.mergeGroup(context.WithoutCancel(ctx), ids, reason, decide)
		if !lockedByOther(err) {
			return res, err
		}
		if time.Now().After(giveUp) {
			return Result{}, fmt.Errorf("%w: %w", ErrBusy, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (w *Writer) mergeGroup(ctx context.Context, ids []uuid.UUID, reason string, decide func(ctx context.Context, tx db.DBTX) (uuid.UUID, error)) (Result, error) {
	return w.inTx(ctx, func(t *tx) error {
		// The entries first: from then on no record or pair can join them,
		// so the next two statements see all there are.
		for _, lock := range []func(context.Context, []uuid.UUID) error{
			t.q.LockEntriesForMerge, t.q.LockProviderEntriesOf, t.q.LockDuplicatesOf,
		} {
			if err := lock(ctx, ids); err != nil {
				return err
			}
		}
		// The rebuild may still meet a sync at the people and tags they
		// share. Giving up soon makes the merge start over, in all but the
		// case MergeGroup describes before PostgreSQL ends the sync.
		if _, err := t.pgtx.Exec(ctx, "SET LOCAL lock_timeout = '250ms'"); err != nil {
			return err
		}
		into, err := decide(ctx, t.pgtx)
		if err != nil {
			return err
		}
		from := slices.DeleteFunc(slices.Clone(ids), func(id uuid.UUID) bool { return id == into })
		if len(from) != len(ids)-1 || len(from) == 0 {
			return errors.New("a merge needs different entries, one of which stays")
		}
		for _, id := range from {
			if err := t.mergeEntry(ctx, id, into, reason); err != nil {
				return err
			}
		}
		return nil
	})
}

// lockedByOther reports whether err is a lock another transaction holds
// (lock_not_available: NOWAIT, or lock_timeout ran out).
func lockedByOther(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "55P03"
}

func (t *tx) mergeEntry(ctx context.Context, from, into uuid.UUID, reason string) error {
	for _, id := range []uuid.UUID{from, into} {
		e, err := t.q.GetEntry(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no entry %s", ErrNotActive, id)
		}
		if err != nil {
			return err
		}
		if e.State != "active" {
			return fmt.Errorf("%w: entry %s is %s", ErrNotActive, id, e.State)
		}
	}
	if err := t.q.MoveProviderEntries(ctx, db.MoveProviderEntriesParams{ToID: uuid.NullUUID{UUID: into, Valid: true}, FromID: uuid.NullUUID{UUID: from, Valid: true}}); err != nil {
		return err
	}
	if err := t.q.MoveFieldLocks(ctx, db.MoveFieldLocksParams{ToID: into, FromID: from}); err != nil {
		return err
	}
	if err := t.q.RepointRedirects(ctx, db.RepointRedirectsParams{ToID: into, FromID: from}); err != nil {
		return err
	}
	if err := t.q.InsertRedirect(ctx, db.InsertRedirectParams{FromID: from, ToID: into, Reason: reason}); err != nil {
		return err
	}
	if err := t.q.SetEntryState(ctx, db.SetEntryStateParams{ID: from, State: "merged", MergedInto: uuid.NullUUID{UUID: into, Valid: true}}); err != nil {
		return err
	}
	t.reindex[from] = true
	t.dirty[into] = true
	t.result.EntriesChanged++
	return nil
}
