// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/catalog"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/duplicates"
)

// gate is an advisory lock that triggers of a test wait at.
const gate = 4711

// hold runs sql in a transaction that stays open until the returned
// function commits it.
func (s *shelf) hold(sql string, args ...any) (release func()) {
	s.t.Helper()
	ctx := context.Background()
	tx, err := s.st.Pool.Begin(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Commit(ctx) }) }
	s.t.Cleanup(release)
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		s.t.Fatal(err)
	}
	return release
}

// on creates a trigger that runs a statement.
func (s *shelf) on(event, when, do string) {
	s.t.Helper()
	s.exec(`CREATE FUNCTION test_hook() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM ` + do + `; RETURN NEW; END $$`)
	s.exec(`CREATE TRIGGER test_hook AFTER ` + event + ` FOR EACH ROW WHEN (` + when + `) EXECUTE FUNCTION test_hook()`)
}

// until waits for a connection to this database that waits for event.
func (s *shelf) until(event string) {
	s.t.Helper()
	for range 2000 {
		var n int
		if err := s.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event = $1`, event).Scan(&n); err != nil {
			s.t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.t.Fatalf("nothing waits for %s", event)
}

func (s *shelf) pairID(x, y string) (id int64) {
	s.t.Helper()
	if err := s.st.Pool.QueryRow(context.Background(), `SELECT id FROM duplicate_candidates
		WHERE entry_a = ANY($1) AND entry_b = ANY($1)`, []any{s.ids[x], s.ids[y]}).Scan(&id); err != nil {
		s.t.Fatal(err)
	}
	return id
}

type merging struct {
	rep duplicates.MergeReport
	err error
}

// start runs the merge beside the test.
func (s *shelf) start(svc *duplicates.Service) <-chan merging {
	done := make(chan merging, 1)
	go func() {
		rep, err := svc.MergeRated(context.Background(), duplicates.MergeOptions{MinSame: 95}, nil, nil)
		done <- merging{rep, err}
	}()
	return done
}

// waiting gives a merge that something blocks the time to get there.
func waiting(t *testing.T, done <-chan merging) {
	t.Helper()
	select {
	case m := <-done:
		t.Fatalf("the merge didn't wait: %+v", m)
	case <-time.After(300 * time.Millisecond):
	}
}

func (s *shelf) skipped(done <-chan merging, reason string) {
	s.t.Helper()
	m := <-done
	if m.err != nil || m.rep.Merged != 0 || m.rep.Failed != 0 || m.rep.Skipped[reason] == 0 {
		s.t.Fatalf("want nothing merged because of %s, got %+v", reason, m)
	}
	if n := s.count("status = 'confirmed'"); n != 0 {
		s.t.Fatalf("%d pairs confirmed", n)
	}
}

func prequelOf(id string) func(e *metadatav1.ProviderEntry) {
	return func(e *metadatav1.ProviderEntry) {
		e.Relations = []*metadatav1.Relation{{Type: metadatav1.RelationType_RELATION_TYPE_PREQUEL, Target: &metadatav1.ExternalId{Provider: "alpha", Id: id}}}
	}
}

// A sync is writing 2, which turns out to be a prequel of 1, when the merge
// of 1 and 2 comes.
func TestMergeRatedWaitsForSync(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		stays        string // the more popular of the two
		event, where string // where the sync pauses
	}{
		"the entry that goes changes": {"1", "INSERT ON entry_relations", "true"},
		// The merge moves no record of this entry, so only its own lock on
		// them makes it wait for a sync that hasn't written the entry yet.
		"the entry that stays changes": {"2", "UPDATE ON provider_entries", "NEW.external_id = '2'"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newShelf(t, 2, config.Duplicates{}, nil)
			s.same("1", "2", 0.99)
			s.exec(`UPDATE entries SET popularity_rank = 1 WHERE id = $1`, s.ids[c.stays])
			s.on(c.event, c.where, fmt.Sprintf("pg_advisory_xact_lock(%d)", gate))
			release := s.hold(`SELECT pg_advisory_xact_lock($1)`, gate)
			synced := make(chan error, 1)
			go func() {
				_, err := s.w.Apply(context.Background(), catalog.Batch{Provider: "alpha",
					Upserts: []*metadatav1.ProviderEntry{rec("alpha", "2", "Glass Harbour", prequelOf("1"))}})
				synced <- err
			}()
			s.until("advisory")
			done := s.start(s.svc)
			waiting(t, done)
			release()
			s.skipped(done, duplicates.SkipChanged)
			if err := <-synced; err != nil {
				t.Fatal(err)
			}
			if s.kept("1") != "1" || s.kept("2") != "2" {
				t.Fatal("merged a work with its prequel")
			}
		})
	}
}

// Someone dismisses 1-3 while the merge of the chain 1-2-3 waits.
func TestMergeRatedDismissedWhileWaiting(t *testing.T) {
	t.Parallel()
	for name, dismiss := range map[string]func(s *shelf){
		"open pair": func(s *shelf) {
			if _, err := s.svc.Dismiss(context.Background(), s.pairID("1", "3"), "test", ""); err != nil {
				s.t.Fatal(err)
			}
		},
		"new pair": func(s *shelf) {
			s.exec(`DELETE FROM duplicate_candidates WHERE id = $1`, s.pairID("1", "3"))
			s.pair("1", "3", "dismissed", "", 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newShelf(t, 3, config.Duplicates{}, nil)
			s.same("1", "2", 0.99)
			s.same("2", "3", 0.99)
			s.pair("1", "3", "open", "", 0)
			release := s.hold(`SELECT 1 FROM provider_entries WHERE external_id IN ('2', '3') FOR UPDATE`)
			done := s.start(s.svc)
			waiting(t, done)
			dismiss(s) // at once: a merge that waits holds nothing
			release()
			s.skipped(done, duplicates.SkipDismissed)
		})
	}
}

// The dismissal isn't committed yet when the merge looks at the pair.
func TestMergeRatedWaitsForDismissal(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 3, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("2", "3", 0.99)
	s.pair("1", "3", "open", "", 0)
	release := s.hold(`UPDATE duplicate_candidates SET status = 'dismissed' WHERE id = $1`, s.pairID("1", "3"))
	done := s.start(s.svc)
	waiting(t, done)
	release()
	s.skipped(done, duplicates.SkipDismissed)
}

// What comes while a merge is on its way waits for it, then sees its result.
func TestMergeRatedOthersWaitForMerge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, other := range map[string]func(s *shelf) error{
		"dismissal": func(s *shelf) error {
			if _, err := s.svc.Dismiss(ctx, s.pairID("1", "3"), "test", ""); !errors.Is(err, duplicates.ErrDecided) {
				return fmt.Errorf("dismissed a merged pair: %v", err) //nolint:errorlint // may be nil
			}
			return nil
		},
		"changed record": func(s *shelf) error {
			_, err := s.w.Apply(ctx, catalog.Batch{Provider: "alpha", Upserts: []*metadatav1.ProviderEntry{rec("alpha", "2", "Glass Harbour", nil)}})
			if err != nil {
				return err
			}
			var n int
			if err := s.st.Pool.QueryRow(ctx, `SELECT count(*) FROM entry_titles WHERE entry_id = $1 AND text = 'Glass Harbour'`, s.ids["1"]).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				return errors.New("the entry that stayed misses the new title")
			}
			return nil
		},
		"new record": func(s *shelf) error {
			_, err := s.w.Apply(ctx, catalog.Batch{Provider: "beta", Upserts: []*metadatav1.ProviderEntry{rec("beta", "1", "Paper Harbour", func(e *metadatav1.ProviderEntry) {
				e.ExternalIds = []*metadatav1.ExternalId{{Provider: "alpha", Id: "2"}}
			})}})
			return err
		},
		"rebuild": func(s *shelf) error {
			_, err := s.w.RebuildAll(ctx, 0, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newShelf(t, 3, config.Duplicates{}, nil)
			s.same("1", "2", 0.99)
			s.same("2", "3", 0.99)
			s.pair("1", "3", "open", "", 0)
			s.exec(`UPDATE entries SET popularity_rank = 1 WHERE id = $1`, s.ids["1"])
			// The merge pauses with everything locked.
			s.on("INSERT ON entry_redirects", fmt.Sprintf("NEW.from_id = '%s'", s.ids["2"]), "pg_sleep(0.5)")
			done := s.start(s.svc)
			s.until("PgSleep")
			if err := other(s); err != nil {
				t.Error(err)
			}
			if m := <-done; m.err != nil || m.rep.Merged != 2 {
				t.Fatalf("merge: %+v", m)
			}
			s.sound()
		})
	}
}

// A dismissal right after the check, before the merge comes to the pair.
func TestMergeRatedDismissedAfterCheck(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 3, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("2", "3", 0.99)
	s.pair("1", "3", "open", "", 0)
	s.on("UPDATE ON duplicate_candidates", "NEW.status = 'confirmed'", "pg_sleep(0.5)")
	id := s.pairID("1", "3")
	done := s.start(s.svc)
	s.until("PgSleep")
	if _, err := s.svc.Dismiss(context.Background(), id, "test", ""); !errors.Is(err, duplicates.ErrDecided) {
		t.Errorf("dismissed a pair that is being merged: %v", err)
	}
	if m := <-done; m.err != nil || m.rep.Merged != 2 {
		t.Fatalf("merge: %+v", m)
	}
	s.sound()
}

// sound checks what must hold after any mix of writers.
func (s *shelf) sound() {
	s.t.Helper()
	for what, sql := range map[string]string{
		"records on an entry that was merged away": `SELECT count(*) FROM provider_entries pe JOIN entries e ON e.id = pe.entry_id WHERE e.state = 'merged'`,
		"redirects to an entry that is gone":       `SELECT count(*) FROM entry_redirects r JOIN entries e ON e.id = r.to_id WHERE e.state = 'merged'`,
		"active entries that redirect":             `SELECT count(*) FROM entry_redirects r JOIN entries e ON e.id = r.from_id WHERE e.state <> 'merged'`,
		"dismissed pairs in one entry": `SELECT count(*) FROM duplicate_candidates c
			LEFT JOIN entry_redirects a ON a.from_id = c.entry_a LEFT JOIN entry_redirects b ON b.from_id = c.entry_b
			WHERE c.status = 'dismissed' AND coalesce(a.to_id, c.entry_a) = coalesce(b.to_id, c.entry_b)`,
	} {
		var n int
		if err := s.st.Pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
			s.t.Fatal(err)
		}
		if n != 0 {
			s.t.Errorf("%d %s", n, what)
		}
	}
}

// A sync that has 2 and wants 1 next, while the merge takes 1 before 2:
// neither may fail, or be chosen as the victim of a deadlock.
func TestMergeRatedOppositeOrderOfSync(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 4, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("3", "4", 0.99)
	// 2 stays, so the merge itself has no reason to touch its record.
	s.exec(`UPDATE entries SET popularity_rank = 1 WHERE id = $1`, s.ids["2"])
	s.on("UPDATE ON provider_entries", "NEW.external_id = '2'", fmt.Sprintf("pg_advisory_xact_lock(%d)", gate))
	release := s.hold(`SELECT pg_advisory_xact_lock($1)`, gate)
	synced := make(chan error, 1)
	go func() {
		_, err := s.w.Apply(context.Background(), catalog.Batch{Provider: "alpha",
			Upserts:  []*metadatav1.ProviderEntry{rec("alpha", "2", "Glass Harbour", nil)},
			Removals: []string{"1"}})
		synced <- err
	}()
	s.until("advisory")
	done := s.start(s.svc)
	waiting(t, done)
	release()
	m := <-done
	if err := <-synced; err != nil {
		t.Fatalf("sync: %v", err)
	}
	if m.err != nil {
		t.Fatal(m.err)
	}
	want(t, m.rep, duplicates.MergeReport{Pairs: 2, Groups: 2, MergedGroups: 1, Merged: 1, Skipped: map[string]int64{duplicates.SkipChanged: 1}})
}

// Syncs, rebuilds, dismissals, confirmations and the job at once.
func TestMergeRatedAmongOtherWriters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const groups = 20
	s := newShelf(t, 3*groups, config.Duplicates{}, nil)
	num := func(g, i int) string { return strconv.Itoa(3*g + i) }
	for g := range groups {
		s.same(num(g, 1), num(g, 2), 0.99)
		s.same(num(g, 2), num(g, 3), 0.99)
		s.pair(num(g, 1), num(g, 3), "open", "", 0)
	}
	dismiss, confirm := map[int]int64{}, map[int]int64{}
	for g := range groups {
		dismiss[g], confirm[g] = s.pairID(num(g, 1), num(g, 3)), s.pairID(num(g, 1), num(g, 2))
	}
	var wg sync.WaitGroup
	run := func(what string, f func() error) {
		wg.Go(func() {
			if err := f(); err != nil {
				t.Errorf("%s: %v", what, err)
			}
		})
	}
	decided := func(err error) error {
		if errors.Is(err, duplicates.ErrDecided) || errors.Is(err, duplicates.ErrNotFound) {
			return nil // the job was faster
		}
		return err
	}
	run("merge", func() error {
		rep, err := s.svc.MergeRated(ctx, duplicates.MergeOptions{MinSame: 95}, nil, func(level, msg, ref string) {
			// A person was faster, between the search and the merge.
			if level == "warning" && msg != "group not merged: "+duplicates.ErrDecided.Error() {
				t.Errorf("%s (%s)", msg, ref)
			}
		})
		t.Logf("%+v", rep)
		return err
	})
	run("sync", func() error {
		for g := groups - 1; g >= 0; g -= 2 { // every other group, backwards
			if _, err := s.w.Apply(ctx, catalog.Batch{Provider: "alpha", Upserts: []*metadatav1.ProviderEntry{
				rec("alpha", num(g, 3), "Glass Harbour "+num(g, 3), nil), rec("alpha", num(g, 1), "Glass Harbour "+num(g, 1), nil),
			}, Removals: []string{num(g, 2)}}); err != nil {
				return err
			}
		}
		return nil
	})
	run("rebuild", func() error { _, err := s.w.RebuildAll(ctx, 7, nil); return err })
	run("dismiss", func() error {
		for g := groups - 1; g >= 0; g -= 3 {
			if _, err := s.svc.Dismiss(ctx, dismiss[g], "test", ""); decided(err) != nil {
				return err
			}
		}
		return nil
	})
	run("confirm", func() error {
		for g := groups - 2; g >= 0; g -= 3 {
			if _, _, err := s.svc.Confirm(ctx, confirm[g], "b", "test", ""); decided(err) != nil {
				return err
			}
		}
		return nil
	})
	wg.Wait()
	s.sound()
}

// Two people confirm 1-2 and 2-3 at the same moment.
func TestConfirmAtTheSameTime(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 3, config.Duplicates{}, nil)
	s.pair("1", "2", "open", "", 0)
	s.pair("2", "3", "open", "", 0)
	first, second := s.pairID("1", "2"), s.pairID("2", "3")
	s.on("INSERT ON entry_redirects", fmt.Sprintf("NEW.from_id = '%s'", s.ids["1"]), "pg_sleep(0.5)")
	done := make(chan error, 1)
	go func() {
		_, _, err := s.svc.Confirm(context.Background(), first, "b", "test", "")
		done <- err
	}()
	s.until("PgSleep")
	if _, _, err := s.svc.Confirm(context.Background(), second, "b", "test", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.kept("1") != "3" || s.kept("2") != "3" {
		t.Fatal("all three should be 3 now")
	}
	s.sound()
}

// A group that stays locked fails alone, and is still open for the next run.
func TestMergeRatedBusyGroup(t *testing.T) {
	t.Parallel()
	s := newShelf(t, 4, config.Duplicates{}, nil)
	s.same("1", "2", 0.99)
	s.same("3", "4", 0.99)
	w := catalog.NewWriter(s.st, catalog.Options{Priority: catalog.Priority{Fallback: []string{"alpha"}}, DisplayLanguage: "en", MergeWait: 200 * time.Millisecond})
	release := s.hold(`SELECT 1 FROM entries WHERE id = $1 FOR KEY SHARE`, s.ids["1"])
	m := <-s.start(duplicates.NewService(s.st, w, nil, config.Duplicates{}))
	if m.err != nil {
		t.Fatal(m.err)
	}
	want(t, m.rep, duplicates.MergeReport{Pairs: 2, Groups: 2, MergedGroups: 1, Merged: 1, Failed: 1})
	// Cancelling doesn't wait for the lock.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := s.svc.MergeRated(ctx, duplicates.MergeOptions{MinSame: 95}, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled while waiting: %v", err)
	}
	release()
	want(t, s.merge(95, false), duplicates.MergeReport{Pairs: 1, Groups: 1, MergedGroups: 1, Merged: 1})
}

// The people and tags entries share are written by syncs too, in an order
// the merge can't choose: it starts over before PostgreSQL would end one of
// the two.
func TestMergeRatedSharedRowsHeldBySync(t *testing.T) {
	t.Parallel()
	mod := func(e *metadatav1.ProviderEntry) { e.Credits = credit("Hana Imaginary") }
	s := newShelf(t, 2, config.Duplicates{}, map[string]func(e *metadatav1.ProviderEntry){"1": mod, "2": mod})
	s.same("1", "2", 0.99)
	// A new writer hasn't met the person yet, as after a restart.
	w := catalog.NewWriter(s.st, catalog.Options{Priority: catalog.Priority{Fallback: []string{"alpha"}}, DisplayLanguage: "en"})
	ctx := context.Background()
	tx, err := s.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM persons FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := s.start(duplicates.NewService(s.st, w, nil, config.Duplicates{}))
	waiting(t, done)
	var id string
	if err := tx.QueryRow(ctx, `SELECT external_id FROM provider_entries WHERE external_id = '1' FOR UPDATE`).Scan(&id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the sync lost: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if m := <-done; m.err != nil || m.rep.Merged != 1 {
		t.Fatalf("merge: %+v", m)
	}
}
