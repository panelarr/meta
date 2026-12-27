// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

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

// A limit lowered while the duplicates job is asking counts for the next pair.
func TestJudgeKeepsToALimitSetDuringTheRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var s *shelf
	var lower sync.Once
	srv, asked := mock(t, "/v1/systemone", func(body map[string]any) (int, any) {
		lower.Do(func() {
			if err := s.svc.SetRatingFilter(ctx, duplicates.RatingFilter{Max: "safe"}); err != nil {
				t.Error(err)
			}
		})
		return sameAnswer(body)
	})
	porn := func(e *metadatav1.ProviderEntry) {
		e.ContentRating = metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC
	}
	s = newShelf(t, 6, config.Duplicates{}, map[string]func(*metadatav1.ProviderEntry){"3": porn, "4": porn})
	// Asked in this order: best score first.
	s.pair("1", "2", "open", "", 0)
	s.pair("3", "4", "open", "", 0)
	s.pair("5", "6", "open", "", 0)
	for i, id := range []string{"1", "3", "5"} {
		s.exec(`UPDATE duplicate_candidates SET score = $2 WHERE entry_a = $1 OR entry_b = $1`, s.ids[id], 0.9-float64(i)/10)
	}
	j, err := duplicates.NewJudge(duplicates.JudgeConfig{Kind: duplicates.KindTypeSafe, URL: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	rep, err := duplicates.JudgeOpen(ctx, s.st.Pool, j, duplicates.JudgeOptions{}, nil, func(_, msg, _ string) { notes = append(notes, msg) })
	if err != nil {
		t.Fatal(err)
	}
	if rep.Judged != 2 || len(*asked) != 2 || s.count("verdict IS NULL") != 1 || len(notes) != 1 {
		t.Fatalf("%+v, %d asked, notes %q", rep, len(*asked), notes)
	}
}

// A limit lowered while groups are being merged counts for the next group.
func TestMergeKeepsToALimitSetDuringTheRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	porn := func(e *metadatav1.ProviderEntry) {
		e.ContentRating = metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC
	}
	s := newShelf(t, 4, config.Duplicates{}, map[string]func(*metadatav1.ProviderEntry){"1": porn, "2": porn, "3": porn, "4": porn})
	s.same("1", "2", 0.99)
	s.same("3", "4", 0.99)
	rep, err := s.svc.MergeRated(ctx, duplicates.MergeOptions{MinSame: 95}, func(done, _ int64, _ duplicates.MergeReport) {
		if done == 1 {
			if err := s.svc.SetRatingFilter(ctx, duplicates.RatingFilter{Max: "safe"}); err != nil {
				t.Error(err)
			}
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MergedGroups != 1 || rep.Merged != 1 || rep.Skipped[duplicates.SkipAboveLimit] != 1 || s.count("status = 'confirmed'") != 1 {
		t.Fatalf("%+v", rep)
	}
}

// Once a change of the limit has returned, no merge it forbids can follow: a
// change waits for the merge that is being made.
func TestSetRatingFilterWaitsForMerge(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 2, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	// Without this the merge would give up at the gate and start over.
	s.on("UPDATE ON duplicate_candidates", "NEW.status = 'confirmed'", fmt.Sprintf("set_config('lock_timeout', '0', true), pg_advisory_xact_lock(%d)", gate))
	release := s.hold(`SELECT pg_advisory_xact_lock($1)`, gate)
	done := s.start(s.svc)
	s.until("advisory")
	set := make(chan error, 1)
	go func() {
		set <- s.svc.SetRatingFilter(context.Background(), duplicates.RatingFilter{Max: "safe", HideUnrated: true})
	}()
	select {
	case err := <-set:
		t.Fatalf("the change didn't wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if m := <-done; m.err != nil || m.rep.Merged != 1 {
		t.Fatalf("%+v", m)
	}
	if err := <-set; err != nil {
		t.Fatal(err)
	}
}
