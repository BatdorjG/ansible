package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const fastCacheTTL = 1 * time.Second

var ilikeEscaper = strings.NewReplacer(
	`\`, `\\`,
	`%`, `\%`,
	`_`, `\_`,
)

type Tweet struct {
	ID          string    `json:"id"`
	UserID      int64     `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
	Content     string    `json:"content"`
	Likes       int       `json:"likes"`
	Retweets    int       `json:"retweets"`
	Comments    int       `json:"comments"`
	CreatedAt   time.Time `json:"created_at"`
}

type timelineCacheEntry struct {
	tweets    []Tweet
	expiresAt time.Time
}

type Repository struct {
	db         *sql.DB
	appMode    string
	buggyDelay time.Duration

	// v2_fast code-level optimizations (prepared stmt + short-lived TTL cache)
	fastTimelineStmt *sql.Stmt
	cacheMu          sync.RWMutex
	timelineCache    map[int]timelineCacheEntry
}

const timelineJoinSQL = `
	SELECT
		t.id,
		t.user_id,
		u.username,
		COALESCE(u.display_name, ''),
		t.content,
		t.likes,
		t.retweets,
		t.comments,
		t.created_at
	FROM tweets t
	JOIN users u ON u.id = t.user_id
	ORDER BY t.created_at DESC, t.id DESC
	LIMIT $1
`

func NewRepository(ctx context.Context, db *sql.DB, cfg Config) (*Repository, error) {
	r := &Repository{
		db:            db,
		appMode:       cfg.AppMode,
		buggyDelay:    cfg.BuggyPerQueryDelay,
		timelineCache: make(map[int]timelineCacheEntry),
	}

	if cfg.AppMode == "v2_fast" {
		stmt, err := db.PrepareContext(ctx, timelineJoinSQL)
		if err != nil {
			return nil, fmt.Errorf("prepare v2_fast timeline statement: %w", err)
		}
		r.fastTimelineStmt = stmt
	}

	return r, nil
}

func (r *Repository) Close() error {
	if r.fastTimelineStmt != nil {
		return r.fastTimelineStmt.Close()
	}
	return nil
}

func (r *Repository) Ping(ctx context.Context) error {
	var one int
	return r.db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
}

func (r *Repository) GetTimeline(ctx context.Context, limit int) ([]Tweet, error) {
	switch r.appMode {
	case "v1":
		return r.getTimelineV1(ctx, limit)
	case "v2_buggy":
		return r.getTimelineBuggy(ctx, limit)
	case "v2_fast":
		return r.getTimelineFast(ctx, limit)
	default:
		return nil, fmt.Errorf("unsupported APP_MODE: %s", r.appMode)
	}
}

// v1: single SQL JOIN.
func (r *Repository) getTimelineV1(ctx context.Context, limit int) ([]Tweet, error) {
	rows, err := r.db.QueryContext(ctx, timelineJoinSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("query v1 timeline: %w", err)
	}
	defer rows.Close()

	return scanTweets(rows, limit)
}

// v2_buggy: deliberate N+1 query pattern with configurable per-query delay.
func (r *Repository) getTimelineBuggy(ctx context.Context, limit int) ([]Tweet, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, user_id, content, likes, retweets, comments, created_at
		FROM tweets
		ORDER BY created_at DESC, id DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("query v2_buggy tweets: %w", err)
	}

	tweets := make([]Tweet, 0, limit)
	for rows.Next() {
		var t Tweet
		if err := rows.Scan(
			&t.ID,
			&t.UserID,
			&t.Content,
			&t.Likes,
			&t.Retweets,
			&t.Comments,
			&t.CreatedAt,
		); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan v2_buggy tweet: %w", err)
		}
		tweets = append(tweets, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate v2_buggy tweets: %w", err)
	}
	// Release connection before issuing N per-tweet lookups.
	rows.Close()

	for i := range tweets {
		if err := r.db.QueryRowContext(ctx, `
			SELECT username, COALESCE(display_name, '')
			FROM users
			WHERE id = $1
		`, tweets[i].UserID).Scan(&tweets[i].Username, &tweets[i].DisplayName); err != nil {
			return nil, fmt.Errorf("query v2_buggy user %d: %w", tweets[i].UserID, err)
		}

		if r.buggyDelay > 0 {
			timer := time.NewTimer(r.buggyDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}

	return tweets, nil
}

// v2_fast: prepared statement + short-lived TTL cache invalidated on writes.
func (r *Repository) getTimelineFast(ctx context.Context, limit int) ([]Tweet, error) {
	now := time.Now()

	r.cacheMu.RLock()
	if entry, ok := r.timelineCache[limit]; ok && now.Before(entry.expiresAt) {
		out := make([]Tweet, len(entry.tweets))
		copy(out, entry.tweets)
		r.cacheMu.RUnlock()
		return out, nil
	}
	r.cacheMu.RUnlock()

	rows, err := r.fastTimelineStmt.QueryContext(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("query v2_fast timeline: %w", err)
	}
	defer rows.Close()

	tweets, err := scanTweets(rows, limit)
	if err != nil {
		return nil, err
	}

	cached := make([]Tweet, len(tweets))
	copy(cached, tweets)

	r.cacheMu.Lock()
	r.timelineCache[limit] = timelineCacheEntry{
		tweets:    cached,
		expiresAt: time.Now().Add(fastCacheTTL),
	}
	r.cacheMu.Unlock()

	return tweets, nil
}

func (r *Repository) invalidateTimelineCache() {
	if r.appMode != "v2_fast" {
		return
	}
	r.cacheMu.Lock()
	clear(r.timelineCache)
	r.cacheMu.Unlock()
}

// SearchTweets uses identical parameterized ILIKE SQL across all modes.
func (r *Repository) SearchTweets(ctx context.Context, query string, limit int) ([]Tweet, error) {
	pattern := "%" + ilikeEscaper.Replace(query) + "%"
	rows, err := r.db.QueryContext(ctx, `
		SELECT
			t.id,
			t.user_id,
			u.username,
			COALESCE(u.display_name, ''),
			t.content,
			t.likes,
			t.retweets,
			t.comments,
			t.created_at
		FROM tweets t
		JOIN users u ON u.id = t.user_id
		WHERE t.content ILIKE $1 ESCAPE '\'
		ORDER BY t.created_at DESC, t.id DESC
		LIMIT $2
	`, pattern, limit)
	if err != nil {
		return nil, fmt.Errorf("search tweets: %w", err)
	}
	defer rows.Close()

	return scanTweets(rows, limit)
}

// CreateTweet ensures the configured user exists and inserts a tweet with a usr_<uuidv7> ID.
func (r *Repository) CreateTweet(ctx context.Context, username, content string) (Tweet, error) {
	idv7, err := uuid.NewV7()
	if err != nil {
		return Tweet{}, fmt.Errorf("generate uuidv7: %w", err)
	}
	tweetID := "usr_" + idv7.String()

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Tweet{}, fmt.Errorf("begin create tweet tx: %w", err)
	}
	defer tx.Rollback()

	var userID int64
	var displayName string
	err = tx.QueryRowContext(ctx, `
		SELECT id, COALESCE(display_name, '')
		FROM users
		WHERE username = $1
	`, username).Scan(&userID, &displayName)

	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO users (username, display_name)
			VALUES ($1, $1)
			ON CONFLICT (username) DO NOTHING
		`, username); err != nil {
			return Tweet{}, fmt.Errorf("ensure user %q: %w", username, err)
		}

		if err := tx.QueryRowContext(ctx, `
			SELECT id, COALESCE(display_name, '')
			FROM users
			WHERE username = $1
		`, username).Scan(&userID, &displayName); err != nil {
			return Tweet{}, fmt.Errorf("lookup user %q after insert: %w", username, err)
		}
	} else if err != nil {
		return Tweet{}, fmt.Errorf("lookup user %q: %w", username, err)
	}

	now := time.Now().UTC()
	var createdAt time.Time
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO tweets (id, user_id, content, likes, retweets, comments, created_at)
		VALUES ($1, $2, $3, 0, 0, 0, $4)
		RETURNING created_at
	`, tweetID, userID, content, now).Scan(&createdAt); err != nil {
		return Tweet{}, fmt.Errorf("insert tweet: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Tweet{}, fmt.Errorf("commit create tweet tx: %w", err)
	}

	r.invalidateTimelineCache()

	return Tweet{
		ID:          tweetID,
		UserID:      userID,
		Username:    username,
		DisplayName: displayName,
		Content:     content,
		Likes:       0,
		Retweets:    0,
		Comments:    0,
		CreatedAt:   createdAt,
	}, nil
}

func scanTweets(rows *sql.Rows, capHint int) ([]Tweet, error) {
	tweets := make([]Tweet, 0, capHint)
	for rows.Next() {
		var t Tweet
		if err := rows.Scan(
			&t.ID,
			&t.UserID,
			&t.Username,
			&t.DisplayName,
			&t.Content,
			&t.Likes,
			&t.Retweets,
			&t.Comments,
			&t.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan tweet row: %w", err)
		}
		tweets = append(tweets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tweet rows: %w", err)
	}
	return tweets, nil
}
