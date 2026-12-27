// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"testing"

	"github.com/google/uuid"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/duplicates"
	"github.com/panelarr/meta/internal/jobs"
)

func TestRatingFilterRatings(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		filter duplicates.RatingFilter
		want   []string
	}{
		{duplicates.RatingFilter{}, []string{}},
		{duplicates.RatingFilter{Max: "safe"}, []string{"safe", "unspecified", "unknown"}},
		{duplicates.RatingFilter{Max: "erotic", HideUnrated: true}, []string{"safe", "suggestive", "erotic"}},
		{duplicates.RatingFilter{HideUnrated: true}, []string{"safe", "suggestive", "erotic", "pornographic"}},
	} {
		if got := c.filter.Ratings(); !slices.Equal(got, c.want) || got == nil {
			t.Errorf("%+v: %v", c.filter, got)
		}
	}
	s := newShelf(t, 1, config.Duplicates{}, nil)
	if err := s.svc.SetRatingFilter(context.Background(), duplicates.RatingFilter{Max: "unknown"}); !errors.Is(err, duplicates.ErrInvalid) {
		t.Fatal(err)
	}
}

// Both jobs leave out a pair with either side above the limit: it costs no
// model request and isn't merged. Lifting the limit brings it back.
func TestJobsKeepToTheRatingFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, asked := mock(t, "/v1/systemone", sameAnswer)
	rated := func(r metadatav1.ContentRating) func(*metadatav1.ProviderEntry) {
		return func(e *metadatav1.ProviderEntry) { e.ContentRating = r }
	}
	safe, porn := rated(metadatav1.ContentRating_CONTENT_RATING_SAFE), rated(metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC)
	// 1+2 safe, 3 safe with 4 above the limit, 5+6 above it, 7 safe with 8 unrated.
	s := newShelf(t, 8, config.Duplicates{Judge: config.Judge{
		Enabled: true, Kind: duplicates.KindTypeSafe, URL: srv.URL, APIKey: "test-key",
	}}, map[string]func(*metadatav1.ProviderEntry){
		"1": safe, "2": safe, "3": safe, "4": porn, "5": porn, "6": porn, "7": safe,
	})
	for i := 1; i < 8; i += 2 {
		s.pair(strconv.Itoa(i), strconv.Itoa(i+1), "open", "", 0)
	}
	m := jobs.New(s.st, slog.New(slog.DiscardHandler), 10)
	m.Add(jobs.Def{ID: duplicates.JobID}, func(ctx context.Context, r *jobs.Recorder) error {
		return s.svc.Run(ctx, r, duplicates.RunOptions{Judge: true, MaxPairs: 10, MaxTokens: 100000})
	})
	m.Add(jobs.Def{ID: duplicates.MergeJobID}, func(ctx context.Context, r *jobs.Recorder) error {
		return s.svc.RunMerge(ctx, r, duplicates.MergeOptions{MinSame: 95, DryRun: true})
	})
	run := func(id string) jobs.Summary {
		t.Helper()
		sum, err := m.RunAndWait(ctx, id, jobs.Request{Trigger: jobs.TriggerManual})
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	// Comparing would drop the pairs, whose titles aren't that similar.
	s.exec(`INSERT INTO job_runs (id, job_id, trigger, status, started_at) VALUES ($1, $2, 'manual', 'succeeded', now() + interval '1 day')`, uuid.New(), duplicates.JobID)
	set := func(f duplicates.RatingFilter) {
		t.Helper()
		if err := s.svc.SetRatingFilter(ctx, f); err != nil {
			t.Fatal(err)
		}
	}

	set(duplicates.RatingFilter{Max: "erotic", HideUnrated: true})
	if sum := run(duplicates.JobID); sum.Counts["judged"] != 1 || len(*asked) != 1 {
		t.Fatalf("limit and no unrated: %+v", sum)
	}
	set(duplicates.RatingFilter{Max: "erotic"})
	if sum := run(duplicates.JobID); sum.Counts["judged"] != 1 || len(*asked) != 2 {
		t.Fatalf("limit: %+v", sum)
	}
	if sum := run(duplicates.MergeJobID); sum.Counts["pairs"] != 2 || sum.Counts["merged"] != 2 {
		t.Fatalf("merge: %+v", sum)
	}
	set(duplicates.RatingFilter{})
	if sum := run(duplicates.JobID); sum.Counts["judged"] != 2 || len(*asked) != 4 {
		t.Fatalf("lifted: %+v", sum)
	}
	if sum := run(duplicates.MergeJobID); sum.Counts["pairs"] != 4 {
		t.Fatalf("merge, lifted: %+v", sum)
	}
	// Ratings already on pairs don't let the merge job past a new limit.
	set(duplicates.RatingFilter{Max: "safe", HideUnrated: true})
	if sum := run(duplicates.MergeJobID); sum.Counts["pairs"] != 1 {
		t.Fatalf("merge, lowered: %+v", sum)
	}
}
