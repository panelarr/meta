// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/duplicates"
)

// A refusal is remembered: the pair isn't asked about again and takes no
// max_pairs place, until it changes or another model is asked.
func TestJudgeOpenRemembersRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		kind, path string
		refusal    any
	}{
		{duplicates.KindTypeSafe, "/v1/systemone", map[string]any{"answers": map[string]any{"same": map[string]any{"type": "refusal"}}}},
		{duplicates.KindOpenAI, "/v1/decisions", map[string]any{"answers": []any{map[string]any{"type": "refusal", "name": "same"}}}},
	} {
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			srv, asked := mock(t, c.path, func(map[string]any) (int, any) { return http.StatusOK, c.refusal })
			s := newShelf(t, 4, config.Duplicates{}, nil)
			s.pair("1", "2", "open", "", 0)
			s.pair("3", "4", "open", "", 0)
			judge := func(model string) duplicates.JudgeReport {
				t.Helper()
				j, err := duplicates.NewJudge(duplicates.JudgeConfig{Kind: c.kind, URL: srv.URL, Model: model, APIKey: "test-key"})
				if err != nil {
					t.Fatal(err)
				}
				rep, err := duplicates.JudgeOpen(ctx, s.st.Pool, j, duplicates.JudgeOptions{MaxPairs: 1}, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				return rep
			}
			// One place per round: the second round reaches the second pair.
			for round := 1; round <= 3; round++ {
				rep := judge("a")
				if want := min(round, 2); len(*asked) != want || rep.Refused != int64(map[bool]int{true: 1}[round <= 2]) {
					t.Fatalf("round %d: %+v after %d requests", round, rep, len(*asked))
				}
			}
			if rep := judge("b"); rep.Refused != 1 || len(*asked) != 3 {
				t.Fatalf("another model: %+v", rep)
			}
			s.change("1")
			s.exec(`DELETE FROM duplicate_candidates`)
			s.pair("1", "2", "open", "", 0)
			if rep := judge("a"); rep.Refused != 1 || len(*asked) != 4 {
				t.Fatalf("a changed pair: %+v", rep)
			}
		})
	}
}
