// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/meta/internal/store/db"
)

// ratings are the content ratings from mildest to strongest.
var ratings = []string{"safe", "suggestive", "erotic", "pornographic"}

// unrated are the stored ratings of entries whose rating isn't known.
var unrated = []string{"unspecified", "unknown"}

// RatingFilter leaves out pairs with an entry above a content rating.
type RatingFilter struct {
	// Max is the highest rating: one of ratings, or "" for no limit.
	Max string
	// HideUnrated also leaves out entries without a known rating.
	HideUnrated bool
}

// Ratings lists the content ratings both entries of a pair must have. It is
// empty, never nil, when the filter leaves nothing out.
func (f RatingFilter) Ratings() []string {
	out := []string{}
	if f.Max == "" && !f.HideUnrated {
		return out
	}
	for _, r := range ratings {
		out = append(out, r)
		if r == f.Max {
			break
		}
	}
	if !f.HideUnrated {
		out = append(out, unrated...)
	}
	return out
}

func (f RatingFilter) validate() error {
	if f.Max != "" && !slices.Contains(ratings, f.Max) {
		return fmt.Errorf("%w: unknown content rating %q", ErrInvalid, f.Max)
	}
	return nil
}

// RatingFilter returns the stored filter.
func (s *Service) RatingFilter(ctx context.Context) (RatingFilter, error) {
	return ratingFilter(ctx, s.q)
}

func ratingFilter(ctx context.Context, q *db.Queries) (RatingFilter, error) {
	row, err := q.GetDuplicateRatingFilter(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return RatingFilter{}, nil
	}
	if err != nil {
		return RatingFilter{}, fmt.Errorf("rating filter: %w", err)
	}
	return RatingFilter{Max: row.MaxContentRating, HideUnrated: row.HideUnrated}, nil
}

// SetRatingFilter stores the filter.
func (s *Service) SetRatingFilter(ctx context.Context, f RatingFilter) error {
	if err := f.validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.st.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, ratingFilterLock); err != nil {
			return err
		}
		return db.New(tx).PutDuplicateRatingFilter(ctx, db.PutDuplicateRatingFilterParams{MaxContentRating: f.Max, HideUnrated: f.HideUnrated})
	})
}

// ratingFilterLock orders changes of the filter and merges: a merge holds it
// shared until it commits, so once a change has returned, nothing the new
// filter leaves out is merged.
const ratingFilterLock = "meta-duplicate-rating-filter"

// allows reports whether the filter, as stored now, leaves all entries in.
func allows(ctx context.Context, tx db.DBTX, ids []uuid.UUID) (bool, error) {
	f, err := ratingFilter(ctx, db.New(tx))
	if err != nil || len(f.Ratings()) == 0 {
		return err == nil, err
	}
	var out bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM entries
		WHERE id = ANY($1) AND content_rating <> ALL($2::text[]))`, ids, f.Ratings()).Scan(&out)
	if err != nil {
		return false, fmt.Errorf("rating filter: %w", err)
	}
	return !out, nil
}

// noteRatingFilter says in a run's notes that pairs are left out.
func noteRatingFilter(f RatingFilter, note func(level, msg, ref string)) {
	if note == nil || len(f.Ratings()) == 0 {
		return
	}
	msg := "pairs with an entry without a content rating are left out"
	if f.Max != "" {
		msg = "pairs with an entry rated above " + f.Max + " are left out"
		if f.HideUnrated {
			msg += ", and pairs with an entry without a content rating"
		}
	}
	note("info", msg, "")
}
