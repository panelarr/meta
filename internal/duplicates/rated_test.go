// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/catalog"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/duplicates"
	"github.com/panelarr/meta/internal/jobs"
	"github.com/panelarr/meta/internal/store/storetest"
)

// shelf is a catalogue of made-up entries "1".."n" of one provider, with
// pairs rated as a test says.
type shelf struct {
	*fixture
	t   testing.TB
	svc *duplicates.Service
	ids map[string]uuid.UUID
}

func newShelf(t testing.TB, n int, cfg config.Duplicates, mod map[string]func(e *metadatav1.ProviderEntry)) *shelf {
	t.Helper()
	st := storetest.New(t)
	w := catalog.NewWriter(st, catalog.Options{Priority: catalog.Priority{Fallback: []string{"alpha"}}, DisplayLanguage: "en"})
	s := &shelf{fixture: &fixture{st: st, w: w}, t: t, svc: duplicates.NewService(st, w, nil, cfg), ids: map[string]uuid.UUID{}}
	recs := make([]*metadatav1.ProviderEntry, 0, n)
	for i := 1; i <= n; i++ {
		id := strconv.Itoa(i)
		recs = append(recs, rec("alpha", id, "Paper Harbour "+id, mod[id]))
	}
	for chunk := range slices.Chunk(recs, 500) {
		if _, err := w.Apply(context.Background(), catalog.Batch{Provider: "alpha", Upserts: chunk}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.Pool.Query(context.Background(), `SELECT external_id, entry_id FROM provider_entries`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ext string
		var id uuid.UUID
		if err := rows.Scan(&ext, &id); err != nil {
			t.Fatal(err)
		}
		s.ids[ext] = id
	}
	return s
}

func (s *shelf) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatal(err)
	}
}

// change syncs an entry again with another title.
func (s *shelf) change(id string) {
	s.t.Helper()
	if _, err := s.w.Apply(context.Background(), catalog.Batch{Provider: "alpha",
		Upserts: []*metadatav1.ProviderEntry{rec("alpha", id, "Glass Harbour "+id, nil)}}); err != nil {
		s.t.Fatal(err)
	}
}

// pair stores a pair about the entries as they are now; choice "" leaves it
// unrated.
func (s *shelf) pair(x, y, status, choice string, same float64) {
	s.t.Helper()
	a, b := s.ids[x], s.ids[y]
	if a.String() > b.String() {
		a, b = b, a
	}
	feats, err := duplicates.LoadFeatures(context.Background(), s.st.Pool, []uuid.UUID{a, b})
	if err != nil {
		s.t.Fatal(err)
	}
	var verdict []byte
	if choice != "" {
		verdict, _ = json.Marshal(duplicates.Verdict{Judge: "test", Same: same, Choice: choice})
	}
	s.exec(`INSERT INTO duplicate_candidates (entry_a, entry_b, status, score, signals, pair_hash, verdict) VALUES ($1, $2, $3, 0.9, '{}', $4, $5)`,
		a, b, status, duplicates.PairHash(feats[a], feats[b]), verdict)
}

func (s *shelf) same(x, y string, same float64) {
	s.t.Helper()
	s.pair(x, y, "open", duplicates.ChoiceSame, same)
}

func (s *shelf) merge(minSame int64, dry bool) duplicates.MergeReport {
	s.t.Helper()
	rep, err := s.svc.MergeRated(context.Background(), duplicates.MergeOptions{MinSame: minSame, DryRun: dry}, nil, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return rep
}

// kept returns which entry an entry is now, by number.
func (s *shelf) kept(id string) string {
	s.t.Helper()
	now := s.entry(s.t.(*testing.T), "alpha", id)
	for k, v := range s.ids {
		if v == now {
			return k
		}
	}
	s.t.Fatalf("entry %s is nowhere", id)
	return ""
}

func (s *shelf) count(where string) (n int) {
	s.t.Helper()
	if err := s.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM duplicate_candidates WHERE `+where).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}

// snapshot is everything a merge writes.
func (s *shelf) snapshot() string {
	s.t.Helper()
	var out strings.Builder
	for _, table := range []string{"duplicate_candidates", "entries", "entry_redirects", "entry_titles", "provider_entries"} {
		var sum string
		if err := s.st.Pool.QueryRow(context.Background(), `SELECT count(*) || md5(coalesce(string_agg(x::text, '|' ORDER BY x::text), '')) FROM `+table+` x`).Scan(&sum); err != nil {
			s.t.Fatal(err)
		}
		out.WriteString(table + " " + sum + "\n")
	}
	return out.String()
}

func want(t *testing.T, got, want duplicates.MergeReport) {
	t.Helper()
	if want.Skipped == nil {
		want.Skipped = map[string]int64{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report %+v, want %+v", got, want)
	}
}

func TestMergeRatedThreshold(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 14, config.Duplicates{}, nil)
	s.same("1", "2", 0.57) // 0.57*100 is less than 57 in floating point
	s.same("3", "4", 0.5699)
	s.same("5", "6", 1)
	s.pair("7", "8", "open", duplicates.ChoiceRelated, 0.99)
	s.pair("9", "10", "open", duplicates.ChoiceDifferent, 0.99)
	s.pair("11", "12", "open", "", 0)
	s.pair("13", "14", "dismissed", duplicates.ChoiceSame, 0.99)
	want(t, s.merge(57, false), duplicates.MergeReport{Pairs: 2, Groups: 2, MergedGroups: 2, Merged: 2})
	if s.kept("1") != s.kept("2") || s.kept("5") != s.kept("6") || s.count("status = 'confirmed'") != 2 || s.count("status = 'open'") != 4 {
		t.Fatal("merged something else")
	}
	for _, bad := range []int64{49, 101} {
		if _, err := s.svc.MergeRated(context.Background(), duplicates.MergeOptions{MinSame: bad}, nil, nil); !errors.Is(err, jobs.ErrInvalidParam) {
			t.Fatalf("min_same %d: %v", bad, err)
		}
	}
}

func TestMergeRatedChangedEntry(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 5, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("2", "3", 0.99) // changes: only this pair is left out
	s.same("4", "5", 0.99)
	s.change("3")
	s.exec(`UPDATE entries SET state = 'removed' WHERE id = $1`, s.ids["5"])
	want(t, s.merge(95, false), duplicates.MergeReport{Pairs: 1, Groups: 1, MergedGroups: 1, Merged: 1,
		Skipped: map[string]int64{duplicates.SkipChanged: 2}})
	if s.kept("1") != s.kept("2") || s.kept("3") != "3" {
		t.Fatal("wrong entries merged")
	}
}

func TestMergeRatedChain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newShelf(t, 5, config.Duplicates{}, nil)
	// Two halves that the last pair joins; 4 is the most popular.
	s.same("1", "2", 0.99)
	s.same("3", "4", 0.9876)
	s.same("2", "3", 0.95)
	s.pair("1", "4", "open", "", 0) // unrated: no objection
	s.pair("4", "5", "open", duplicates.ChoiceDifferent, 0.1)
	s.exec(`UPDATE entries SET popularity_rank = 20 WHERE id = $1`, s.ids["1"])
	s.exec(`UPDATE entries SET popularity_rank = 3 WHERE id = $1`, s.ids["4"])
	want(t, s.merge(95, false), duplicates.MergeReport{Pairs: 3, Groups: 1, MergedGroups: 1, Merged: 3})
	for _, id := range []string{"1", "2", "3", "4"} {
		if got := s.kept(id); got != "4" {
			t.Fatalf("%s went into %s, not the most popular", id, got)
		}
	}
	var redirects int
	if err := s.st.Pool.QueryRow(ctx, `SELECT count(*) FROM entry_redirects WHERE to_id = $1`, s.ids["4"]).Scan(&redirects); err != nil || redirects != 3 {
		t.Fatalf("redirects: %d %v", redirects, err)
	}
	rows, err := s.st.Pool.Query(ctx, `SELECT note FROM duplicate_candidates WHERE status = 'confirmed' AND decided_by = $1 AND decided_at IS NOT NULL ORDER BY id`, duplicates.DecidedAutomatically)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var notes []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		notes = append(notes, n)
	}
	if len(notes) != 3 || !strings.Contains(notes[0], "99%") || !strings.Contains(notes[1], "98.76%") || !strings.Contains(notes[2], "rated 95%") {
		t.Fatalf("confirmed pairs: %q", notes)
	}
	if s.count("status = 'open'") != 1 {
		t.Fatal("the pair with 5 should be the only open one")
	}
}

// Each case is a chain 1-2-3 that would merge but for one thing about 1
// and 3, which no qualifying pair connects.
func TestMergeRatedSkipsGroups(t *testing.T) {
	t.Parallel()
	anilist := func(id string) func(e *metadatav1.ProviderEntry) {
		return func(e *metadatav1.ProviderEntry) {
			e.ExternalIds = []*metadatav1.ExternalId{{Provider: "anilist", Id: id}}
		}
	}
	mods := func(m map[string]func(e *metadatav1.ProviderEntry)) map[string]func(e *metadatav1.ProviderEntry) {
		return m
	}
	for name, c := range map[string]struct {
		mod    map[string]func(e *metadatav1.ProviderEntry)
		cfg    config.Duplicates
		before func(s *shelf)
		skip   string
	}{
		"nothing": {},
		"dismissed": {skip: duplicates.SkipDismissed, before: func(s *shelf) {
			s.pair("1", "3", "dismissed", "", 0)
		}},
		"dismissed before a merge": {skip: duplicates.SkipDismissed, before: func(s *shelf) {
			// A person kept 3 and 4 apart, then 4 became part of 1.
			s.pair("3", "4", "dismissed", "", 0)
			if _, err := s.w.MergeEntries(context.Background(), s.ids["4"], s.ids["1"], "test"); err != nil {
				s.t.Fatal(err)
			}
		}},
		"rated lower": {skip: duplicates.SkipRatedLower, before: func(s *shelf) {
			s.same("1", "3", 0.94)
		}},
		"rated related": {skip: duplicates.SkipRatedLower, before: func(s *shelf) {
			s.pair("1", "3", "open", duplicates.ChoiceRelated, 0.96)
		}},
		"rated, then changed": {skip: duplicates.SkipRatedLower, before: func(s *shelf) {
			s.same("1", "3", 0.99)
			s.exec(`UPDATE duplicate_candidates SET pair_hash = 'old'`)
		}},
		"related": {skip: duplicates.SkipRelated, mod: mods(map[string]func(e *metadatav1.ProviderEntry){
			"3": func(e *metadatav1.ProviderEntry) {
				e.Relations = []*metadatav1.Relation{{Type: metadatav1.RelationType_RELATION_TYPE_PREQUEL, Target: &metadatav1.ExternalId{Provider: "alpha", Id: "1"}}}
			},
		})},
		"different IDs": {skip: duplicates.SkipConflictingIDs, mod: mods(map[string]func(e *metadatav1.ProviderEntry){
			"1": anilist("100"), "3": anilist("200"),
		})},
		"same provider": {skip: duplicates.SkipSameProvider, cfg: config.Duplicates{SkipSameProvider: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newShelf(t, 4, c.cfg, c.mod)
			if c.before != nil {
				c.before(s)
			}
			s.same("1", "2", 0.99)
			s.same("2", "3", 0.99)
			exp := duplicates.MergeReport{Pairs: 2, Groups: 1, MergedGroups: 1, Merged: 2}
			if c.skip != "" {
				exp = duplicates.MergeReport{Pairs: 2, Groups: 1, Skipped: map[string]int64{c.skip: 1}}
				if name == "rated, then changed" {
					exp.Skipped[duplicates.SkipChanged] = 1 // the pair itself
				}
			}
			before := s.snapshot()
			want(t, s.merge(95, false), exp)
			if c.skip != "" && s.snapshot() != before {
				t.Fatal("a skipped group was touched")
			}
		})
	}
}

func TestMergeRatedGroupLimit(t *testing.T) {
	t.Parallel()
	n := duplicates.MaxGroup
	s := newShelf(t, 2*n+1, config.Duplicates{}, nil)
	for i := 1; i < n; i++ { // as many as allowed
		s.same(strconv.Itoa(i), strconv.Itoa(i+1), 0.99)
	}
	for i := n + 1; i <= 2*n; i++ { // one more
		s.same(strconv.Itoa(i), strconv.Itoa(i+1), 0.99)
	}
	want(t, s.merge(95, false), duplicates.MergeReport{Pairs: int64(2*n - 1), Groups: 2, MergedGroups: 1, Merged: int64(n - 1),
		Skipped: map[string]int64{duplicates.SkipTooLarge: 1}})
	if s.count("status = 'open'") != n {
		t.Fatal("the large group should stay open")
	}
}

func TestMergeRatedDryRun(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 14, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("2", "3", 0.96)
	s.same("4", "5", 0.99)
	s.same("5", "6", 0.99)
	s.pair("4", "6", "dismissed", "", 0)
	s.same("7", "8", 0.99)
	s.change("8")
	s.same("9", "10", 0.95)
	s.pair("10", "11", "open", duplicates.ChoiceDifferent, 0)
	s.same("12", "13", 0.99)
	s.same("13", "14", 0.99)
	s.same("12", "14", 0.7)
	before := s.snapshot()
	dry := s.merge(95, true)
	if s.snapshot() != before {
		t.Fatal("the dry run wrote something")
	}
	want(t, dry, duplicates.MergeReport{Pairs: 7, Groups: 4, MergedGroups: 2, Merged: 3,
		Skipped: map[string]int64{duplicates.SkipDismissed: 1, duplicates.SkipChanged: 1, duplicates.SkipRatedLower: 1}})
	want(t, s.merge(95, false), dry)
	if s.snapshot() == before {
		t.Fatal("the real run wrote nothing")
	}
}

// A real run told what the dry run counted merges that or nothing.
func TestMergeRatedExpectMerged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newShelf(t, 8, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("2", "3", 0.99)
	s.same("4", "5", 0.99)
	s.same("6", "7", 0.99)
	s.same("7", "8", 0.99)
	s.pair("6", "8", "dismissed", "", 0)
	n := s.merge(95, true).Merged
	if n != 3 {
		t.Fatalf("dry run: %d", n)
	}
	before := s.snapshot()
	run := func(expect int64, dry bool, progress func(done, total int64, rep duplicates.MergeReport)) (duplicates.MergeReport, error) {
		return s.svc.MergeRated(ctx, duplicates.MergeOptions{MinSame: 95, DryRun: dry, ExpectMerged: &expect}, progress, nil)
	}
	for _, other := range []int64{n - 1, n + 1, 0} {
		rep, err := run(other, false, nil)
		if !errors.Is(err, duplicates.ErrUnexpected) || !strings.Contains(err.Error(), "would merge 3 entries") ||
			!strings.Contains(err.Error(), fmt.Sprintf("but %d were expected", other)) || !strings.Contains(err.Error(), "check again") {
			t.Fatalf("expecting %d: %v", other, err)
		}
		want(t, rep, duplicates.MergeReport{Pairs: 5, Groups: 3})
	}
	if rep, err := run(99, true, nil); err != nil || rep.Merged != n {
		t.Fatalf("a dry run ignores it: %+v %v", rep, err)
	}
	if s.snapshot() != before {
		t.Fatal("something was written")
	}
	// 6-7-8 wasn't part of the number, so it stays even when it could be
	// merged by the time its turn comes.
	rep, err := run(n, false, func(done, _ int64, _ duplicates.MergeReport) {
		if done == 1 {
			s.exec(`UPDATE duplicate_candidates SET status = 'open' WHERE status = 'dismissed'`)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	want(t, rep, duplicates.MergeReport{Pairs: 5, Groups: 3, MergedGroups: 2, Merged: 3, Skipped: map[string]int64{duplicates.SkipDismissed: 1}})
}

func TestMergeRatedCancelAndContinue(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 6, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("3", "4", 0.99)
	s.same("5", "6", 0.99)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rep, err := s.svc.MergeRated(ctx, duplicates.MergeOptions{MinSame: 95}, func(done, total int64, _ duplicates.MergeReport) {
		if done == 1 && total == 3 {
			cancel()
		}
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	want(t, rep, duplicates.MergeReport{Pairs: 3, Groups: 3, MergedGroups: 1, Merged: 1})
	if s.count("status = 'confirmed'") != 1 || s.count("status = 'open'") != 2 {
		t.Fatal("cancelling should stop between groups")
	}
	want(t, s.merge(95, false), duplicates.MergeReport{Pairs: 2, Groups: 2, MergedGroups: 2, Merged: 2})
	want(t, s.merge(95, false), duplicates.MergeReport{})
}

// What happens while a run is on its way counts for the groups to come.
func TestMergeRatedLooksAgainBeforeEachGroup(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 6, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("3", "4", 0.99)
	s.same("5", "6", 0.99)
	rep, err := s.svc.MergeRated(context.Background(), duplicates.MergeOptions{MinSame: 95}, func(done, _ int64, _ duplicates.MergeReport) {
		if done == 1 {
			s.change("4")
			s.exec(`UPDATE duplicate_candidates SET status = 'dismissed' WHERE $1 IN (entry_a, entry_b)`, s.ids["5"])
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want(t, rep, duplicates.MergeReport{Pairs: 3, Groups: 3, MergedGroups: 1, Merged: 1,
		Skipped: map[string]int64{duplicates.SkipChanged: 1, duplicates.SkipDismissed: 1}})
}

func TestMergeRatedFailingGroup(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 5, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("2", "3", 0.99)
	s.same("4", "5", 0.99)
	// The first group stays at 1; its second merge fails.
	s.exec(`UPDATE entries SET popularity_rank = 1 WHERE id = $1`, s.ids["1"])
	s.exec(fmt.Sprintf(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.from_id = '%s' THEN RAISE EXCEPTION 'no room on the shelf'; END IF; RETURN NEW; END $$`, s.ids["3"]))
	s.exec(`CREATE TRIGGER refuse BEFORE INSERT ON entry_redirects FOR EACH ROW EXECUTE FUNCTION refuse()`)
	var notes []string
	rep, err := s.svc.MergeRated(context.Background(), duplicates.MergeOptions{MinSame: 95}, nil, func(level, msg, ref string) {
		notes = append(notes, level+" "+msg+" "+ref)
	})
	if err != nil {
		t.Fatal(err)
	}
	want(t, rep, duplicates.MergeReport{Pairs: 3, Groups: 2, MergedGroups: 1, Merged: 1, Failed: 1})
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "warning") || !strings.Contains(notes[0], "no room") || !strings.Contains(notes[0], s.ids["3"].String()) {
		t.Fatalf("notes: %q", notes)
	}
	// All of the group or nothing: 2 isn't part of 1 either.
	if s.kept("2") != "2" || s.kept("4") != s.kept("5") || s.count("status = 'open'") != 2 {
		t.Fatal("the failed group was left half merged")
	}
	s.exec(`DROP TRIGGER refuse ON entry_redirects`)
	want(t, s.merge(95, false), duplicates.MergeReport{Pairs: 2, Groups: 1, MergedGroups: 1, Merged: 2})
}

func sameAnswer(map[string]any) (int, any) {
	return http.StatusOK, map[string]any{"answers": map[string]any{"same": 0.99, "relation": map[string]any{"choice": duplicates.ChoiceSame}},
		"usage": map[string]int{"input_tokens": 100}}
}

// The jobs as an admin runs them: rating with the run's own limits, then
// the merge.
func TestJobsRateAndMerge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, asked := mock(t, "/v1/systemone", sameAnswer)
	s := newShelf(t, 8, config.Duplicates{Judge: config.Judge{
		Enabled: true, Kind: duplicates.KindTypeSafe, URL: srv.URL, APIKey: "test-key", MaxPairs: 1, MaxTokens: 100,
	}}, nil)
	for i := 1; i < 8; i += 2 {
		s.pair(strconv.Itoa(i), strconv.Itoa(i+1), "open", "", 0)
	}
	m := jobs.New(s.st, slog.New(slog.DiscardHandler), 10)
	var opts duplicates.RunOptions
	m.Add(jobs.Def{ID: duplicates.JobID}, func(ctx context.Context, r *jobs.Recorder) error { return s.svc.Run(ctx, r, opts) })
	dry := true
	m.Add(jobs.Def{ID: duplicates.MergeJobID}, func(ctx context.Context, r *jobs.Recorder) error {
		return s.svc.RunMerge(ctx, r, duplicates.MergeOptions{MinSame: 95, DryRun: dry})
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
	for _, bad := range []duplicates.RunOptions{{MaxPairs: 0, MaxTokens: 1}, {MaxPairs: 100001, MaxTokens: 1}, {MaxPairs: 1, MaxTokens: 0}} {
		opts = bad
		if _, err := m.RunAndWait(ctx, duplicates.JobID, jobs.Request{Trigger: jobs.TriggerManual}); !errors.Is(err, jobs.ErrInvalidParam) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	opts = duplicates.RunOptions{Judge: true, MaxPairs: 2, MaxTokens: 1000}
	if sum := run(duplicates.JobID); sum.Counts["judged"] != 2 || len(*asked) != 2 {
		t.Fatalf("max_pairs: %+v", sum)
	}
	opts = duplicates.RunOptions{Judge: true, MaxPairs: 10, MaxTokens: 100}
	if sum := run(duplicates.JobID); sum.Counts["judged"] != 1 || len(*asked) != 3 {
		t.Fatalf("max_tokens: %+v", sum)
	}
	first := run(duplicates.MergeJobID)
	if !strings.Contains(first.Message, "nothing changed") || first.Counts["merged"] != 3 || s.count("status = 'open'") != 4 {
		t.Fatalf("dry run: %+v", first)
	}
	dry = false
	second := run(duplicates.MergeJobID)
	if !maps.Equal(first.Counts, second.Counts) || !strings.HasPrefix(second.Message, "merged 3 entries into 3") || s.count("status = 'open'") != 1 {
		t.Fatalf("real run: %+v after %+v", second, first)
	}
}

// TestMergeRatedScale rates and merges META_SCALE_PAIRS synthetic pairs,
// one request after the other, e.g. 5000.
func TestMergeRatedScale(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("META_SCALE_PAIRS"))
	if n == 0 {
		t.Skip("set META_SCALE_PAIRS to run")
	}
	ctx := context.Background()
	srv, asked := mock(t, "/v1/systemone", sameAnswer)
	s := newShelf(t, 2*n, config.Duplicates{}, nil)
	// Every tenth pair continues the one before as a chain.
	at := 0
	for i := range n {
		if i%10 != 9 {
			at++
		}
		s.pair(strconv.Itoa(at), strconv.Itoa(at+1), "open", "", 0)
		at++
	}
	s.exec("ANALYZE")
	j, err := duplicates.NewJudge(duplicates.JudgeConfig{Kind: duplicates.KindTypeSafe, URL: srv.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	jr, err := duplicates.JudgeOpen(ctx, s.st.Pool, j, duplicates.JudgeOptions{MaxPairs: n, MaxTokens: 1 << 40}, nil, nil)
	if err != nil || jr.Judged != int64(n) || len(*asked) != n {
		t.Fatalf("rated %+v (%d requests): %v", jr, len(*asked), err)
	}
	t.Logf("rated %d pairs in %s", n, time.Since(start))
	start = time.Now()
	dry := s.merge(95, true)
	t.Logf("dry run in %s: %+v", time.Since(start), dry)
	start = time.Now()
	real := s.merge(95, false)
	t.Logf("real run in %s: %+v", time.Since(start), real)
	want(t, real, dry)
	if real.Merged != int64(n) || s.count("status = 'confirmed'") != n {
		t.Fatalf("merged %+v", real)
	}
}
