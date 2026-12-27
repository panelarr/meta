// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/meta/internal/jobs"
	"github.com/panelarr/meta/internal/store/db"
)

// MergeJobID is the job that merges the pairs the decision model rated as
// the same work.
const MergeJobID = "merge_duplicates"

// DecidedAutomatically is who decided the pairs that job merged.
const DecidedAutomatically = "automatic (" + MergeJobID + ")"

// MaxGroup is the most entries merged into one without a person. Works
// listed more often than this are rare; a longer chain of pairs is more
// likely a series of look-alikes.
const MaxGroup = 5

// maxSkipNotes caps the notes about skipped groups, so they don't push out
// the ones about failures (a run keeps jobs.MaxNotes).
const maxSkipNotes = jobs.MaxNotes / 2

// Why a group is left to a person, besides the skip reasons of Score.
const (
	SkipTooLarge   = "too_large"
	SkipDismissed  = "dismissed"
	SkipRatedLower = "rated_lower"
	// SkipAboveLimit counts groups the rating filter came to leave out
	// while the run was under way.
	SkipAboveLimit = "above_limit"
	// SkipChanged counts pairs, not groups: the verdict is about entries
	// that have changed since.
	SkipChanged = "changed"
)

var skipTexts = map[string]string{
	SkipTooLarge:       fmt.Sprintf("the group has more than %d entries", MaxGroup),
	SkipDismissed:      "two of the entries were dismissed as different works",
	SkipRatedLower:     "two of the entries have a rating that doesn't qualify",
	SkipAboveLimit:     "the rating filter leaves out one of the entries",
	SkipChanged:        "an entry changed during the run",
	SkipRelated:        "two of the entries are related works",
	SkipConflictingIDs: "two of the entries have different IDs at another site",
	SkipSameProvider:   "two of the entries come from the same provider only",
	SkipInactive:       "an entry is no longer active",
}

// MergeOptions tune MergeRated.
type MergeOptions struct {
	// MinSame is the lowest rating to merge, in percent.
	MinSame int64
	// DryRun only counts.
	DryRun bool
	// ExpectMerged, when set, is the number of entries a person agreed to
	// merge (MergeReport.Merged of a dry run): when a real run would merge
	// another number, it merges nothing. A dry run ignores it.
	ExpectMerged *int64
}

// ErrUnexpected is returned when a run would merge another number of
// entries than expected.
var ErrUnexpected = errors.New("nothing merged")

// MergeReport is what MergeRated did, or would do in a dry run.
type MergeReport struct {
	// Pairs that qualify, and the groups they form.
	Pairs, Groups int64
	// MergedGroups became one entry each; Merged entries went into them.
	MergedGroups, Merged int64
	// Failed groups are as they were before.
	Failed int64
	// Skipped groups by reason; for SkipChanged, pairs.
	Skipped map[string]int64
}

// ratedPair is an open pair the model rated.
type ratedPair struct {
	id      int64
	a, b    uuid.UUID
	hash    []byte
	verdict Verdict
}

func (p ratedPair) qualifies(minSame int64) bool {
	// Dividing keeps the edge exact: 0.57*100 is less than 57.
	return p.verdict.Choice == ChoiceSame && p.verdict.Same >= float64(minSame)/100
}

// current reports whether the verdict is about the entries as they are now.
func (p ratedPair) current(feats map[uuid.UUID]*Features) bool {
	a, b := feats[p.a], feats[p.b]
	return a != nil && b != nil && a.State == "active" && b.State == "active" && bytes.Equal(p.hash, PairHash(a, b))
}

// group is entries that qualifying pairs connect.
type group struct {
	entries []uuid.UUID
	pairs   []ratedPair
}

// RunMerge is the merge_duplicates job.
func (s *Service) RunMerge(ctx context.Context, r *jobs.Recorder, opts MergeOptions) error {
	count := func(rep MergeReport) {
		r.Set("pairs", rep.Pairs)
		r.Set("groups", rep.Groups)
		r.Set("merged_groups", rep.MergedGroups)
		r.Set("merged", rep.Merged)
		r.Set("failed", rep.Failed)
		for k, v := range rep.Skipped {
			r.Set("skipped_"+k, v)
		}
	}
	rep, err := s.MergeRated(ctx, opts, func(done, total int64, rep MergeReport) {
		count(rep)
		r.Progress(ctx, "merge", done, total, "groups")
	}, r.Note)
	count(rep)
	if err != nil {
		return err
	}
	verb := "merged"
	if opts.DryRun {
		verb = "dry run, nothing changed: would merge"
	}
	r.Message("%s %d entries into %d (%d pairs rated %d%% or more); %d of %d groups left for a person",
		verb, rep.Merged, rep.MergedGroups, rep.Pairs, opts.MinSame, rep.Groups-rep.MergedGroups, rep.Groups)
	return nil
}

// MergeRated merges the open pairs the decision model rated as the same
// work with at least opts.MinSame percent. Pairs that share an entry form a
// group, which becomes one entry or, when anything speaks against any two
// of its entries, stays open as a whole. Groups are independent: one that
// fails is noted, and cancelling stops before the next one.
func (s *Service) MergeRated(ctx context.Context, opts MergeOptions, progress func(done, total int64, rep MergeReport), note func(level, msg, ref string)) (MergeReport, error) {
	rep := MergeReport{Skipped: map[string]int64{}}
	if opts.MinSame < 50 || opts.MinSame > 100 {
		return rep, fmt.Errorf("%w: min_same must be 50..100", jobs.ErrInvalidParam)
	}
	filter, err := s.RatingFilter(ctx)
	if err != nil {
		return rep, err
	}
	noteRatingFilter(filter, note)
	groups, err := s.ratedGroups(ctx, opts.MinSame, filter.Ratings(), &rep)
	if err != nil {
		return rep, err
	}
	var left map[*group]string
	if opts.ExpectMerged != nil && !opts.DryRun {
		if left, err = s.expect(ctx, groups, opts); err != nil {
			return rep, err
		}
	}
	skipNotes := 0
	for i, g := range groups {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		ref := joinIDs(g.entries)
		skip, err := left[g], error(nil)
		if skip == "" {
			skip, err = s.mergeGroup(ctx, g, opts)
		}
		switch {
		case err != nil && ctx.Err() != nil:
			return rep, ctx.Err()
		case err != nil:
			rep.Failed++
			if note != nil {
				note("warning", "group not merged: "+err.Error(), ref)
			}
		case skip != "":
			n := int64(1)
			if skip == SkipChanged {
				n = int64(len(g.pairs))
			}
			rep.Skipped[skip] += n
			if skipNotes++; note != nil && skipNotes <= maxSkipNotes {
				note("info", "group left for a person: "+skipTexts[skip], ref)
			}
		default:
			rep.MergedGroups++
			rep.Merged += int64(len(g.entries) - 1)
		}
		if progress != nil {
			progress(int64(i+1), int64(len(groups)), rep)
		}
	}
	return rep, nil
}

// expect checks every group as a dry run does, before anything is merged,
// and fails unless that makes opts.ExpectMerged entries. It returns why the
// groups it didn't count are left to a person; the run leaves them too, so
// it never merges one that wasn't part of the number.
func (s *Service) expect(ctx context.Context, groups []*group, opts MergeOptions) (map[*group]string, error) {
	left := map[*group]string{}
	var merged int64
	for _, g := range groups {
		skip, err := s.checkGroup(ctx, s.st.Pool, g, opts.MinSame)
		if err != nil {
			return nil, err
		}
		if skip != "" {
			left[g] = skip
			continue
		}
		merged += int64(len(g.entries) - 1)
	}
	if merged != *opts.ExpectMerged {
		return nil, fmt.Errorf("%w: this run would merge %d entries, but %d were expected (expect_merged); the pairs have changed, so check again with a dry run",
			ErrUnexpected, merged, *opts.ExpectMerged)
	}
	return left, nil
}

// ratedGroups finds the qualifying pairs and groups them. Pairs with an entry
// outside ratings, when it isn't empty, are not looked at.
func (s *Service) ratedGroups(ctx context.Context, minSame int64, ratings []string, rep *MergeReport) ([]*group, error) {
	rows, err := s.st.Pool.Query(ctx, `SELECT id, entry_a, entry_b, pair_hash, verdict FROM duplicate_candidates c
		WHERE status = 'open' AND verdict IS NOT NULL
			AND (cardinality($1::text[]) = 0 OR NOT EXISTS (SELECT 1 FROM entries e
				WHERE e.id IN (c.entry_a, c.entry_b) AND e.content_rating <> ALL($1::text[])))
		ORDER BY id`, ratings)
	if err != nil {
		return nil, err
	}
	rated, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ratedPair, error) {
		var p ratedPair
		var verdict []byte
		if err := row.Scan(&p.id, &p.a, &p.b, &p.hash, &verdict); err != nil {
			return p, err
		}
		return p, json.Unmarshal(verdict, &p.verdict)
	})
	if err != nil {
		return nil, err
	}
	var pairs []ratedPair
	for _, p := range rated {
		if p.qualifies(minSame) {
			pairs = append(pairs, p)
		}
	}

	var groups []*group
	of := map[uuid.UUID]*group{}
	for chunk := range slices.Chunk(pairs, 500) {
		ids := make([]uuid.UUID, 0, 2*len(chunk))
		for _, p := range chunk {
			ids = append(ids, p.a, p.b)
		}
		feats, err := LoadFeatures(ctx, s.st.Pool, ids)
		if err != nil {
			return nil, err
		}
		for _, p := range chunk {
			if !p.current(feats) {
				rep.Skipped[SkipChanged]++
				continue
			}
			rep.Pairs++
			ga, gb := of[p.a], of[p.b]
			switch {
			case ga == nil && gb == nil:
				ga = &group{entries: []uuid.UUID{p.a, p.b}}
				groups = append(groups, ga)
			case ga == nil:
				ga = gb
				ga.entries = append(ga.entries, p.a)
			case gb == nil:
				ga.entries = append(ga.entries, p.b)
			case ga != gb: // the pair joins two groups
				ga.entries = append(ga.entries, gb.entries...)
				ga.pairs = append(ga.pairs, gb.pairs...)
				for _, id := range gb.entries {
					of[id] = ga
				}
				gb.entries = nil
			}
			ga.pairs = append(ga.pairs, p)
			of[p.a], of[p.b] = ga, ga
		}
	}
	groups = slices.DeleteFunc(groups, func(g *group) bool { return len(g.entries) == 0 })
	rep.Groups = int64(len(groups))
	return groups, nil
}

// errSkipped ends a merge that something speaks against.
var errSkipped = errors.New("left for a person")

// mergeGroup merges one group, unless something speaks against it; then it
// says why. The check is part of the merge's transaction, on locked rows: a
// sync or a decision that comes first counts, one that comes later waits.
func (s *Service) mergeGroup(ctx context.Context, g *group, opts MergeOptions) (skip string, err error) {
	if opts.DryRun || len(g.entries) > MaxGroup {
		return s.checkGroup(ctx, s.st.Pool, g, opts.MinSame)
	}
	decisions := make([]db.DecideDuplicateParams, 0, len(g.pairs))
	for _, p := range g.pairs {
		decisions = append(decisions, db.DecideDuplicateParams{ID: p.id, DecidedBy: DecidedAutomatically,
			Note: fmt.Sprintf("rated %s%% the same work (merging from %d%%)", percent(p.verdict.Same), opts.MinSame)})
	}
	_, _, err = s.merge(ctx, g.entries, func(ctx context.Context, tx db.DBTX, ids []uuid.UUID) (uuid.UUID, error) {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext($1))`, ratingFilterLock); err != nil {
			return uuid.Nil, err
		}
		var err error
		if skip, err = s.checkGroup(ctx, tx, g, opts.MinSame); err != nil {
			return uuid.Nil, err
		}
		if skip != "" {
			return uuid.Nil, errSkipped
		}
		return s.mostPopular(ctx, tx, ids)
	}, "rated duplicate", decisions)
	if errors.Is(err, errSkipped) {
		return skip, nil
	}
	return "", err
}

// checkGroup looks at a group as it is now and returns why it can't be
// merged without a person, or "". Every two of its entries count, not only
// the pairs that connect them.
func (s *Service) checkGroup(ctx context.Context, tx db.DBTX, g *group, minSame int64) (string, error) {
	// The filter may have changed since the run started.
	if ok, err := allows(ctx, tx, g.entries); err != nil {
		return "", err
	} else if !ok {
		return SkipAboveLimit, nil
	}
	if len(g.entries) > MaxGroup {
		return SkipTooLarge, nil
	}
	feats, err := LoadFeatures(ctx, tx, g.entries)
	if err != nil {
		return "", err
	}
	// A sync may have changed an entry since the run started.
	for _, p := range g.pairs {
		if !p.current(feats) {
			return SkipChanged, nil
		}
	}
	for i, a := range g.entries {
		for _, b := range g.entries[i+1:] {
			if _, _, skip := Score(feats[a], feats[b], Options{SkipSameProvider: s.cfg.SkipSameProvider}); skip != "" {
				return skip, nil
			}
		}
	}

	// Pairs among the entries. A dismissal still counts when one of its
	// entries has been merged into a member since.
	rows, err := tx.Query(ctx, `
		WITH ids AS (
			SELECT id, id AS now FROM unnest($1::uuid[]) AS id
			UNION ALL
			SELECT from_id, to_id FROM entry_redirects WHERE to_id = ANY($1)
		)
		SELECT c.id, c.entry_a, c.entry_b, c.pair_hash, coalesce(c.verdict, '{}'), c.status = 'dismissed'
		FROM duplicate_candidates c JOIN ids a ON a.id = c.entry_a JOIN ids b ON b.id = c.entry_b
		WHERE a.now <> b.now AND (c.status = 'dismissed'
			OR (c.status = 'open' AND c.verdict IS NOT NULL AND a.id = a.now AND b.id = b.now))`, g.entries)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	lower := false
	for rows.Next() {
		var p ratedPair
		var verdict []byte
		var dismissed bool
		if err := rows.Scan(&p.id, &p.a, &p.b, &p.hash, &verdict, &dismissed); err != nil {
			return "", err
		}
		if dismissed {
			return SkipDismissed, nil
		}
		if err := json.Unmarshal(verdict, &p.verdict); err != nil {
			return "", err
		}
		lower = lower || !p.qualifies(minSame) || !p.current(feats)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if lower {
		return SkipRatedLower, nil
	}
	return "", nil
}

// percent writes a probability as a percentage with at most two decimals.
func percent(p float64) string {
	return strconv.FormatFloat(math.Round(p*10000)/100, 'f', -1, 64)
}

func joinIDs(ids []uuid.UUID) string {
	var b bytes.Buffer
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(id.String())
	}
	return b.String()
}
