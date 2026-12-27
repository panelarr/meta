// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/duplicates"
)

// A 200 answer with no rating in it is a failure, never "0 % the same".
func TestJudgeAnswerWithoutRating(t *testing.T) {
	t.Parallel()
	openai := func(answers ...any) map[string]any { return map[string]any{"answers": answers} }
	state := func(same any) map[string]any { return map[string]any{"answers": map[string]any{"same": same}} }
	for _, c := range []struct {
		name, kind, path string
		answer           any
	}{
		{"openai, no answers", duplicates.KindOpenAI, "/v1/decisions", openai()},
		{"openai, relation only", duplicates.KindOpenAI, "/v1/decisions", openai(map[string]any{"name": "relation", "choice": "same_work"})},
		{"openai, no probability", duplicates.KindOpenAI, "/v1/decisions", openai(map[string]any{"name": "same"})},
		{"openai, null", duplicates.KindOpenAI, "/v1/decisions", openai(map[string]any{"name": "same", "probability": nil})},
		{"typesafe, no number", duplicates.KindTypeSafe, "/v1/systemone", state(map[string]any{"type": "noul"})},
		{"typesafe, a string", duplicates.KindTypeSafe, "/v1/systemone", state("likely")},
		{"typesafe, null", duplicates.KindTypeSafe, "/v1/systemone", state(nil)},
		{"clef, no number", duplicates.KindClef, "/run", map[string]any{"success": true, "result": state(map[string]any{})}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			srv, _ := mock(t, c.path, func(map[string]any) (int, any) { return http.StatusOK, c.answer })
			url := srv.URL
			if c.kind == duplicates.KindClef {
				url += c.path
			}
			j, err := duplicates.NewJudge(duplicates.JudgeConfig{Kind: c.kind, URL: url, APIKey: "test-key"})
			if err != nil {
				t.Fatal(err)
			}
			v, err := j.Judge(context.Background(), sideA, sideB)
			if err == nil || errors.Is(err, duplicates.ErrRefused) {
				t.Fatalf("verdict %+v, err %v", v, err)
			}
		})
	}
}

// A judge that answers without a rating leaves the pair unrated and nothing
// cached, so it is asked again.
func TestJudgeOpenDoesNotStoreAnUnratedAnswer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, asked := mock(t, "/v1/systemone", func(map[string]any) (int, any) {
		return http.StatusOK, map[string]any{"answers": map[string]any{"same": map[string]any{}}}
	})
	s := newShelf(t, 2, config.Duplicates{}, nil)
	s.pair("1", "2", "open", "", 0)
	j, _ := duplicates.NewJudge(duplicates.JudgeConfig{Kind: duplicates.KindTypeSafe, URL: srv.URL, APIKey: "test-key"})
	for round := 1; round <= 2; round++ {
		rep, err := duplicates.JudgeOpen(ctx, s.st.Pool, j, duplicates.JudgeOptions{}, nil, nil)
		if err != nil || rep.Failed != 1 || rep.Judged != 0 || len(*asked) != round {
			t.Fatalf("round %d: %+v %v", round, rep, err)
		}
	}
	var stored int
	if err := s.st.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM duplicate_verdicts) +
		(SELECT count(*) FROM duplicate_candidates WHERE verdict IS NOT NULL)`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("%d stored, %v", stored, err)
	}
}

// Declining only the relation question doesn't throw away the rating.
func TestOpenAIRefusedRelationKeepsRating(t *testing.T) {
	t.Parallel()
	srv, _ := mock(t, "/v1/decisions", func(map[string]any) (int, any) {
		return http.StatusOK, map[string]any{"answers": []any{
			map[string]any{"type": "predicate", "name": "same", "probability": 0.97},
			map[string]any{"type": "refusal", "name": "relation"},
		}}
	})
	j, _ := duplicates.NewJudge(duplicates.JudgeConfig{Kind: duplicates.KindOpenAI, URL: srv.URL, APIKey: "test-key"})
	if v, err := j.Judge(context.Background(), sideA, sideB); err != nil || v.Same != 0.97 || v.Choice != "" {
		t.Fatalf("%+v %v", v, err)
	}
}

// A rating of exactly 0 is an answer.
func TestJudgeRatingZero(t *testing.T) {
	t.Parallel()
	srv, _ := mock(t, "/v1/systemone", func(map[string]any) (int, any) {
		return http.StatusOK, map[string]any{"answers": map[string]any{"same": map[string]any{"noul": 0}}}
	})
	j, _ := duplicates.NewJudge(duplicates.JudgeConfig{Kind: duplicates.KindTypeSafe, URL: srv.URL, APIKey: "test-key"})
	if v, err := j.Judge(context.Background(), sideA, sideB); err != nil || v.Same != 0 {
		t.Fatalf("%+v %v", v, err)
	}
}
