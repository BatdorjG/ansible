-- app/schema.sql
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- Baseline indexes


CREATE TABLE IF NOT EXISTS users (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    username TEXT UNIQUE NOT NULL,
    display_name TEXT,
    created_at TIMESTAMPTZ DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS tweets (
    id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id),
    content TEXT NOT NULL,
    likes INT NOT NULL DEFAULT 0 CHECK (likes >= 0),
    retweets INT NOT NULL DEFAULT 0 CHECK (retweets >= 0),
    comments INT NOT NULL DEFAULT 0 CHECK (comments >= 0),
    created_at TIMESTAMPTZ NOT NULL
);

-- Unlogged staging table: skips WAL writes during bulk \copy
CREATE UNLOGGED TABLE IF NOT EXISTS staging_tweets (
    id TEXT,
    username TEXT,
    name TEXT,
    text TEXT,
    date TIMESTAMPTZ,
    likes INT,
    retweets INT,
    comments INT
);

-- Baseline indexes (Section 5.3 & 6.2)
CREATE INDEX IF NOT EXISTS idx_tweets_created_at_id
    ON tweets (created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_tweets_user_id
    ON tweets (user_id);

CREATE INDEX IF NOT EXISTS idx_tweets_content_trgm
    ON tweets USING GIN (content gin_trgm_ops);
