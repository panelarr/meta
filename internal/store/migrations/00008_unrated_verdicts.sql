-- +goose Up
-- A decision model's answer with no rating in it used to be stored as "0 % the
-- same". A stored 0 that the relation doesn't bear out ("different" would) may
-- be one of those, so it is forgotten and the next run asks again. A true one
-- is asked again once, too.
DELETE FROM duplicate_verdicts
WHERE (verdict->>'same')::float8 = 0 AND coalesce(verdict->>'choice', '') <> 'different';

UPDATE duplicate_candidates SET verdict = NULL, updated_at = now()
WHERE status = 'open' AND (verdict->>'same')::float8 = 0 AND coalesce(verdict->>'choice', '') <> 'different';

-- +goose Down
-- Forgotten answers stay forgotten: they are asked again.
SELECT 1;
