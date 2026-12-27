-- +goose Up
-- Pairs a decision model declined to rate, by the pair's content and the
-- judge, as verdicts are: it isn't asked about an unchanged pair again.
CREATE TABLE duplicate_refusals (
    pair_hash  bytea NOT NULL,
    judge      text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (pair_hash, judge)
);

-- +goose Down
DROP TABLE duplicate_refusals;
