-- +goose Up
-- The highest content rating of the duplicate pairs shown, rated and merged,
-- set through the API by the server in front of meta. No row: no limit. It is
-- stored because scheduled jobs have nobody to ask.
CREATE TABLE duplicate_rating_filter (
    id                 integer PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    max_content_rating text NOT NULL DEFAULT '' CHECK (max_content_rating IN ('', 'safe', 'suggestive', 'erotic', 'pornographic')),
    hide_unrated       boolean NOT NULL DEFAULT false,
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE duplicate_rating_filter;
