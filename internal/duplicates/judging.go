// SPDX-License-Identifier: GPL-3.0-or-later

package duplicates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/panelarr/meta/internal/store/db"
)

// JudgeOptions limit a judging round.
type JudgeOptions struct {
	// MinScore: only pairs scoring at least this are sent. Default 0.6.
	MinScore float64
	// MaxPairs per run. Default 200.
	MaxPairs int
	// MaxTokens per run (input tokens; the APIs charge for those). Default
	// 500,000.
	MaxTokens int64
	// Covers sends cover images to judges that take them.
	Covers bool
}

func (o *JudgeOptions) defaults() {
	if o.MinScore <= 0 {
		o.MinScore = 0.6
	}
	if o.MaxPairs <= 0 {
		o.MaxPairs = 200
	}
	if o.MaxTokens <= 0 {
		o.MaxTokens = 500000
	}
}

// maxFailures in a row mean that the API is down or the key is wrong, and
// each further pair would only cost the time of its retries.
const maxFailures = 5

// JudgeReport is what a judging round did.
type JudgeReport struct {
	Judged int64
	Cached int64
	Failed int64
	// Refused pairs are ones the model declined to rate. They keep no
	// verdict, aren't asked about again while unchanged, and are not part of
	// Failed.
	Refused int64
	Tokens  int64
	// Stopped says why the round stopped early, if it did.
	Stopped string
}

// JudgeOpen asks j about the best open pairs that have no verdict yet. An
// unchanged pair already judged by the same judge and model reuses that
// verdict instead of a new request. The round stops when the judge fails
// maxFailures times in a row; what was judged stays, and the next round goes
// on with the rest. A refusal is an answer about one pair, not a failure of
// the judge. Pairs the rating filter leaves out aren't sent; it is read again
// before each request, so a change counts during the round. progress and note
// may be nil.
func JudgeOpen(ctx context.Context, pool *pgxpool.Pool, j Judge, opts JudgeOptions, progress func(done, total int64, rep JudgeReport), note func(level, msg, ref string)) (JudgeReport, error) {
	opts.defaults()
	var rep JudgeReport
	filter, err := ratingFilter(ctx, db.New(pool))
	if err != nil {
		return rep, err
	}
	noteRatingFilter(filter, note)
	rows, err := pool.Query(ctx, `SELECT id, entry_a, entry_b, pair_hash FROM duplicate_candidates c
		WHERE status = 'open' AND verdict IS NULL AND score >= $1
			AND NOT EXISTS (SELECT 1 FROM duplicate_refusals r WHERE r.pair_hash = c.pair_hash AND r.judge = $3)
			AND (cardinality($4::text[]) = 0 OR NOT EXISTS (SELECT 1 FROM entries e
				WHERE e.id IN (c.entry_a, c.entry_b) AND e.content_rating <> ALL($4::text[])))
		ORDER BY score DESC, id LIMIT $2`, opts.MinScore, opts.MaxPairs, j.Key(), filter.Ratings())
	if err != nil {
		return rep, err
	}
	type cand struct {
		id   int64
		a, b uuid.UUID
		hash []byte
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		err := r.Scan(&c.id, &c.a, &c.b, &c.hash)
		return c, err
	})
	if err != nil {
		return rep, err
	}
	hc := &http.Client{Timeout: 15 * time.Second}
	report := func(done int) {
		if progress != nil {
			progress(int64(done), int64(len(list)), rep)
		}
	}
	failures := 0 // in a row
	leftOut := false
	for i, c := range list {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		report(i)
		var cached []byte
		err := pool.QueryRow(ctx, `SELECT verdict FROM duplicate_verdicts WHERE pair_hash = $1 AND judge = $2`, c.hash, j.Key()).Scan(&cached)
		switch {
		case err == nil:
			if _, err := pool.Exec(ctx, `UPDATE duplicate_candidates SET verdict = $2, updated_at = now() WHERE id = $1`, c.id, cached); err != nil {
				return rep, err
			}
			rep.Cached++
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return rep, err
		}
		if rep.Tokens >= opts.MaxTokens {
			rep.Stopped = "the token limit of the run (max_tokens) was reached"
			return rep, nil
		}
		a, err := LoadSide(ctx, pool, hc, c.a, opts.Covers)
		if err != nil {
			return rep, err
		}
		b, err := LoadSide(ctx, pool, hc, c.b, opts.Covers)
		if err != nil {
			return rep, err
		}
		// Last thing before the pair is sent: loading covers takes a while.
		ok, err := allows(ctx, pool, []uuid.UUID{c.a, c.b})
		if err != nil {
			return rep, err
		}
		if !ok {
			if !leftOut && note != nil {
				note("info", "the rating filter changed during the run: pairs it now leaves out are not sent", "")
			}
			leftOut = true
			continue
		}
		v, err := j.Judge(ctx, a, b)
		if err != nil {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			if note != nil {
				note("warning", err.Error(), c.a.String()+" "+c.b.String())
			}
			// The judge works: this also ends a row of failures. Otherwise
			// the best pairs, if refused, would stop every round at them.
			var refused *RefusedError
			if errors.As(err, &refused) {
				rep.Tokens += refused.Tokens
			}
			if errors.Is(err, ErrRefused) {
				if _, err := pool.Exec(ctx, `INSERT INTO duplicate_refusals (pair_hash, judge) VALUES ($1, $2)
					ON CONFLICT DO NOTHING`, c.hash, j.Key()); err != nil {
					return rep, err
				}
				rep.Refused++
				failures = 0
				continue
			}
			rep.Failed++
			if failures++; failures >= maxFailures {
				rep.Stopped = fmt.Sprintf("the decision model failed %d times in a row: %s", failures, err)
				report(i + 1)
				return rep, nil
			}
			continue
		}
		failures = 0
		rep.Judged++
		rep.Tokens += v.Tokens
		raw, err := json.Marshal(v)
		if err != nil {
			return rep, err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO duplicate_verdicts (pair_hash, judge, verdict) VALUES ($1, $2, $3)
			ON CONFLICT (pair_hash, judge) DO UPDATE SET verdict = EXCLUDED.verdict, created_at = now()`, c.hash, j.Key(), raw); err != nil {
			return rep, err
		}
		if _, err := pool.Exec(ctx, `UPDATE duplicate_candidates SET verdict = $2, updated_at = now() WHERE id = $1`, c.id, raw); err != nil {
			return rep, err
		}
	}
	report(len(list))
	return rep, nil
}

// LoadSide loads what a judge is told about an entry. With covers, the
// cover image is fetched (at most 2 MB).
func LoadSide(ctx context.Context, pool *pgxpool.Pool, hc *http.Client, id uuid.UUID, covers bool) (Side, error) {
	var s Side
	var year *int32
	var cover []byte
	var titles, langs []string
	err := pool.QueryRow(ctx, `
		SELECT e.type, e.status, e.original_language, e.year, coalesce(e.cover, 'null'),
			coalesce((SELECT array_agg(t.text ORDER BY t.position) FROM entry_titles t WHERE t.entry_id = e.id), '{}'),
			coalesce((SELECT array_agg(t.language ORDER BY t.position) FROM entry_titles t WHERE t.entry_id = e.id), '{}'),
			coalesce((SELECT array_agg(DISTINCT p.name) FROM entry_credits c JOIN persons p ON p.id = c.person_id WHERE c.entry_id = e.id), '{}'),
			coalesce((SELECT d.text FROM entry_descriptions d WHERE d.entry_id = e.id
				ORDER BY (d.language = 'en') DESC, d.position LIMIT 1), '')
		FROM entries e WHERE e.id = $1`, id).Scan(&s.Type, &s.Status, &s.Language, &year, &cover, &titles, &langs, &s.People, &s.Description)
	if err != nil {
		return s, err
	}
	if year != nil {
		s.Year = int(*year)
	}
	for i, t := range titles {
		s.Titles = append(s.Titles, TitleText{Text: t, Language: langs[i]})
	}
	s.Description = excerpt(s.Description, 400)
	if covers {
		var img struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(cover, &img) == nil && strings.HasPrefix(img.URL, "http") {
			s.Cover, s.CoverType = fetch(ctx, hc, img.URL)
		}
	}
	return s, nil
}

// excerpt cuts text to about n bytes at a word boundary.
func excerpt(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	if i := strings.LastIndexByte(cut, ' '); i > n/2 {
		cut = cut[:i]
	}
	return cut + "…"
}

// fetch downloads an image; failures just leave it out.
func fetch(ctx context.Context, hc *http.Client, url string) ([]byte, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, ""
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, ""
	}
	defer res.Body.Close()
	typ := res.Header.Get("Content-Type")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(typ, "image/") {
		return nil, ""
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20+1))
	if err != nil || len(data) > 2<<20 {
		return nil, ""
	}
	return data, typ
}
