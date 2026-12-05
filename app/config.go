package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr         string
	AppMode            string
	DeploySlot         string
	DBHost             string
	DBPort             int
	DBName             string
	DBUser             string
	DBPassword         string
	DBSSLMode          string
	DBMaxOpenConns     int
	DBMaxIdleConns     int
	DBConnMaxLifetime  time.Duration
	BuggyPerQueryDelay time.Duration
	TestUsername       string
	TimelineMaxLimit   int
	MaxTweetLength     int
}

func LoadConfig() (Config, error) {
	cfg := Config{
		AppMode:      getEnv("APP_MODE", "v1"),
		DeploySlot:   getEnv("DEPLOY_SLOT", "chirp-a"),
		DBHost:       getEnv("DB_HOST", "127.0.0.1"),
		DBName:       getEnv("DB_NAME", "chirp"),
		DBUser:       getEnv("DB_USER", "chirp"),
		DBPassword:   os.Getenv("DB_PASSWORD"),
		DBSSLMode:    getEnv("DB_SSLMODE", "disable"),
		TestUsername: getEnv("TEST_USERNAME", "chirp_bench"),
	}

	// Listen address: prefer LISTEN_ADDR, fall back to PORT (default 8081)
	if addr := strings.TrimSpace(os.Getenv("LISTEN_ADDR")); addr != "" {
		cfg.ListenAddr = addr
	} else {
		port := getEnv("PORT", "8081")
		if strings.HasPrefix(port, ":") {
			cfg.ListenAddr = port
		} else {
			cfg.ListenAddr = "127.0.0.1:" + port
		}
	}

	switch cfg.AppMode {
	case "v1", "v2_buggy", "v2_fast":
	default:
		return Config{}, fmt.Errorf("invalid APP_MODE %q: must be one of v1, v2_buggy, v2_fast", cfg.AppMode)
	}

	switch cfg.DeploySlot {
	case "chirp-a", "chirp-b":
	default:
		return Config{}, fmt.Errorf("invalid DEPLOY_SLOT %q: must be chirp-a or chirp-b", cfg.DeploySlot)
	}

	if cfg.DBPassword == "" {
		return Config{}, fmt.Errorf("DB_PASSWORD is required")
	}

	var err error
	if cfg.DBPort, err = getEnvInt("DB_PORT", 5432, 1, 65535); err != nil {
		return Config{}, err
	}
	if cfg.DBMaxOpenConns, err = getEnvInt("DB_MAX_OPEN_CONNS", 25, 1, 1000); err != nil {
		return Config{}, err
	}
	if cfg.DBMaxIdleConns, err = getEnvInt("DB_MAX_IDLE_CONNS", 10, 0, cfg.DBMaxOpenConns); err != nil {
		return Config{}, err
	}
	if cfg.TimelineMaxLimit, err = getEnvInt("TIMELINE_MAX_LIMIT", 100, 1, 1000); err != nil {
		return Config{}, err
	}
	if cfg.MaxTweetLength, err = getEnvInt("MAX_TWEET_LENGTH", 280, 1, 10000); err != nil {
		return Config{}, err
	}
	if cfg.DBConnMaxLifetime, err = getEnvDuration("DB_CONN_MAX_LIFETIME", 30*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.BuggyPerQueryDelay, err = getEnvDuration("BUGGY_PER_QUERY_DELAY", 2*time.Millisecond); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// DSN builds a PostgreSQL connection URI with properly escaped credentials.
func (c Config) DSN() string {
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.DBUser, c.DBPassword),
		Host:   net.JoinHostPort(c.DBHost, strconv.Itoa(c.DBPort)),
		Path:   c.DBName,
	}
	q := u.Query()
	q.Set("sslmode", c.DBSSLMode)
	u.RawQuery = q.Encode()
	return u.String()
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback, minVal, maxVal int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", key, raw, err)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("%s=%d out of range [%d, %d]", key, v, minVal, maxVal)
	}
	return v, nil
}

func getEnvDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", key, raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s must be non-negative", key)
	}
	return d, nil
}
