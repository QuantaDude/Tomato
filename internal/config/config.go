package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	HTTPAddr             string
	DatabaseURL          string
	RedisAddr            string
	RedisPassword        string
	RedisDB              int
	JWTSecret            string
	WebhookSecret        string
	AdminEmail           string
	AdminPassword        string
	DefaultLat           float64
	DefaultLng           float64
	DefaultRiderCapacity int
	EvalEnabled          bool
	RunWorker            bool
	LogLevel             string
}

// Fallbacks used when the operator does not set ADMIN_* env vars.
const (
	DefaultAdminEmail = "admin@tomato.local"
	// DefaultAdminPassword and PublishedJWTSecret ship in the repository, so
	// they are development values: outside development or test they refuse
	// to boot rather than authenticate strangers with known credentials.
	DefaultAdminPassword = "admin-change-me-1234"
	PublishedJWTSecret   = "local-development-secret-change-this-before-deploying-123456"
)

// IsDevelopmentEnv reports whether an APP_ENV spelling means development or
// test; production, staging and anything unset do not.
func IsDevelopmentEnv(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "development", "dev", "test", "testing":
		return true
	}
	return false
}

func Load() (Config, error) {
	cfg := Config{
		HTTPAddr:      value("HTTP_ADDR", ":8080"),
		DatabaseURL:   value("DATABASE_URL", "postgres://tomato:tomato@localhost:5432/tomato?sslmode=disable"),
		RedisAddr:     value("REDIS_ADDR", "localhost:6379"),
		RedisPassword: os.Getenv("REDIS_PASSWORD"),
		JWTSecret:     os.Getenv("JWT_SECRET"),
		WebhookSecret: os.Getenv("WEBHOOK_SECRET"),
		AdminEmail:    value("ADMIN_EMAIL", DefaultAdminEmail),
		AdminPassword: value("ADMIN_PASSWORD", DefaultAdminPassword),
		EvalEnabled:   false,
		LogLevel:      strings.ToLower(value("LOG_LEVEL", "info")),
	}

	defaultLat, err := strconv.ParseFloat(value("DEFAULT_LAT", "28.6139"), 64)
	if err != nil || defaultLat < -90 || defaultLat > 90 {
		return Config{}, errors.New("DEFAULT_LAT must be a latitude between -90 and 90")
	}
	cfg.DefaultLat = defaultLat

	defaultLng, err := strconv.ParseFloat(value("DEFAULT_LNG", "77.2090"), 64)
	if err != nil || defaultLng < -180 || defaultLng > 180 {
		return Config{}, errors.New("DEFAULT_LNG must be a longitude between -180 and 180")
	}
	cfg.DefaultLng = defaultLng

	capacity, err := strconv.Atoi(value("DEFAULT_RIDER_CAPACITY", "2"))
	if err != nil || capacity < 1 || capacity > 50 {
		return Config{}, errors.New("DEFAULT_RIDER_CAPACITY must be an integer between 1 and 50")
	}
	cfg.DefaultRiderCapacity = capacity

	redisDB, err := strconv.Atoi(value("REDIS_DB", "0"))
	if err != nil || redisDB < 0 {
		return Config{}, fmt.Errorf("REDIS_DB must be a non-negative integer")
	}
	cfg.RedisDB = redisDB

	evalEnabled, err := strconv.ParseBool(value("EVAL_ENABLED", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("EVAL_ENABLED must be true or false: %w", err)
	}
	cfg.EvalEnabled = evalEnabled

	runWorker, err := strconv.ParseBool(value("RUN_WORKER", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("RUN_WORKER must be true or false: %w", err)
	}
	cfg.RunWorker = runWorker

	if len(cfg.JWTSecret) < 32 {
		return Config{}, errors.New("JWT_SECRET must be at least 32 bytes")
	}
	if cfg.WebhookSecret == "" {
		return Config{}, errors.New("WEBHOOK_SECRET must not be empty")
	}
	if !strings.Contains(cfg.AdminEmail, "@") || len(cfg.AdminEmail) > 254 {
		return Config{}, errors.New("ADMIN_EMAIL must be a valid email address")
	}
	if len(cfg.AdminPassword) < 8 {
		return Config{}, errors.New("ADMIN_PASSWORD must be at least 8 bytes")
	}
	if cfg.HTTPAddr == "" || cfg.DatabaseURL == "" || cfg.RedisAddr == "" {
		return Config{}, errors.New("HTTP_ADDR, DATABASE_URL and REDIS_ADDR must not be empty")
	}
	// outside development and test the published secrets refuse to boot:
	// anyone could log in as admin or forge tokens with them
	if !IsDevelopmentEnv(os.Getenv("APP_ENV")) {
		if cfg.JWTSecret == PublishedJWTSecret {
			return Config{}, errors.New("JWT_SECRET is the published .env.example value; " +
				"set a real secret or run with APP_ENV=development or test")
		}
		if cfg.AdminPassword == DefaultAdminPassword {
			return Config{}, errors.New("ADMIN_PASSWORD is the default; " +
				"set a real password or run with APP_ENV=development or test")
		}
	}
	return cfg, nil
}

func value(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
