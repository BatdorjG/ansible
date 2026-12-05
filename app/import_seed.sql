-- app/import_seed.sql

BEGIN;

INSERT INTO users (username, display_name)
SELECT DISTINCT ON (username)
    username,
    coalesce(name, '')
FROM staging_tweets
WHERE username IS NOT NULL AND username <> ''
ORDER BY username, date DESC
ON CONFLICT (username) DO NOTHING;

INSERT INTO tweets (id, user_id, content, likes, retweets, comments, created_at)
SELECT
    s.id,
    u.id,
    s.text,
    greatest(0, coalesce(s.likes, 0)),
    greatest(0, coalesce(s.retweets, 0)),
    greatest(0, coalesce(s.comments, 0)),
    s.date
FROM staging_tweets s
JOIN users u ON u.username = s.username
WHERE s.id IS NOT NULL
  AND s.id <> ''
  AND s.text IS NOT NULL
  AND s.date IS NOT NULL
ON CONFLICT (id) DO NOTHING;

TRUNCATE TABLE staging_tweets;

COMMIT;
