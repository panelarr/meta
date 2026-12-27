-- SPDX-License-Identifier: GPL-3.0-or-later

-- name: GetJudgeSettings :one
SELECT * FROM judge_settings WHERE id = 1;

-- name: PutJudgeSettings :exec
INSERT INTO judge_settings (id, enabled, kind, url, model, api_key_sealed, covers, updated_at)
VALUES (1, @enabled, @kind, @url, @model, @api_key_sealed, @covers, now())
ON CONFLICT (id) DO UPDATE
SET enabled = EXCLUDED.enabled, kind = EXCLUDED.kind, url = EXCLUDED.url, model = EXCLUDED.model,
    api_key_sealed = EXCLUDED.api_key_sealed, covers = EXCLUDED.covers, updated_at = now();

-- name: DeleteJudgeSettings :exec
DELETE FROM judge_settings WHERE id = 1;

-- name: ListDuplicateCandidates :many
SELECT * FROM duplicate_candidates
WHERE (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status'))
  AND score >= @min_score
  AND (NOT @judged_only::bool OR verdict IS NOT NULL)
  -- ratings: the content ratings both entries must have; empty: any.
  AND (cardinality(@ratings::text[]) = 0 OR NOT EXISTS (SELECT 1 FROM entries e
      WHERE e.id IN (duplicate_candidates.entry_a, duplicate_candidates.entry_b) AND e.content_rating <> ALL(@ratings::text[])))
ORDER BY score DESC, id
LIMIT @lim OFFSET @off;

-- name: CountDuplicateCandidates :one
SELECT count(*) FROM duplicate_candidates
WHERE (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status'))
  AND score >= @min_score
  AND (NOT @judged_only::bool OR verdict IS NOT NULL)
  -- ratings: the content ratings both entries must have; empty: any.
  AND (cardinality(@ratings::text[]) = 0 OR NOT EXISTS (SELECT 1 FROM entries e
      WHERE e.id IN (duplicate_candidates.entry_a, duplicate_candidates.entry_b) AND e.content_rating <> ALL(@ratings::text[])));

-- name: GetDuplicateRatingFilter :one
SELECT * FROM duplicate_rating_filter WHERE id = 1;

-- name: PutDuplicateRatingFilter :exec
INSERT INTO duplicate_rating_filter (id, max_content_rating, hide_unrated, updated_at)
VALUES (1, @max_content_rating, @hide_unrated, now())
ON CONFLICT (id) DO UPDATE
SET max_content_rating = EXCLUDED.max_content_rating, hide_unrated = EXCLUDED.hide_unrated, updated_at = now();

-- name: GetDuplicateCandidate :one
SELECT * FROM duplicate_candidates WHERE id = @id;

-- name: DecideDuplicate :one
UPDATE duplicate_candidates
SET status = @status, decided_at = now(), decided_by = @decided_by, note = @note, updated_at = now()
WHERE id = @id AND status = 'open'
RETURNING *;

-- name: ReopenDuplicate :one
UPDATE duplicate_candidates
SET status = 'open', decided_at = NULL, decided_by = '', note = '', updated_at = now()
WHERE id = @id AND status = 'dismissed'
RETURNING *;

-- name: LockDuplicatesOf :exec
-- Every undecided or dismissed pair of the entries, and of entries merged
-- into them before.
SELECT c.id FROM duplicate_candidates c
WHERE c.status <> 'confirmed'
  AND (c.entry_a = ANY(ARRAY(SELECT unnest(@ids::uuid[]) UNION SELECT r.from_id FROM entry_redirects r WHERE r.to_id = ANY(@ids::uuid[])))
    OR c.entry_b = ANY(ARRAY(SELECT unnest(@ids::uuid[]) UNION SELECT r.from_id FROM entry_redirects r WHERE r.to_id = ANY(@ids::uuid[]))))
ORDER BY c.id
FOR UPDATE NOWAIT;

-- name: DropOpenDuplicatesOf :exec
-- Pairs of an entry that just got merged away are moot.
DELETE FROM duplicate_candidates
WHERE status = 'open' AND (entry_a = @entry_id OR entry_b = @entry_id);
