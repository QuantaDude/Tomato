package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	HTTPAddr      string
	DatabaseURL   string
	RedisAddr     string
	RedisPassword string
	RedisDB       int
	JWTSecret     string
	WebhookSecret string
	EvalEnabled   bool
	LogLevel      string
}

func Load() (Config, error) {
	cfg := Config{
		HTTPAddr:      value("HTTP_ADDR", ":8080"),
		DatabaseURL:   value("DATABASE_URL", "postgres://tomato:tomato@localhost:5432/tomato?sslmode=disable"),
		RedisAddr:     value("REDIS_ADDR", "localhost:6379"),
		RedisPassword: os.Getenv("REDIS_PASSWORD"),
		JWTSecret:     os.Getenv("JWT_SECRET"),
		WebhookSecret: os.Getenv("WEBHOOK_SECRET"),
		EvalEnabled:   false,
		LogLevel:      strings.ToLower(value("LOG_LEVEL", "info")),
	}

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

	if len(cfg.JWTSecret) < 32 {
		return Config{}, errors.New("JWT_SECRET must be at least 32 bytes")
	}
	if cfg.WebhookSecret == "" {
		return Config{}, errors.New("WEBHOOK_SECRET must not be empty")
	}
	if cfg.HTTPAddr == "" || cfg.DatabaseURL == "" || cfg.RedisAddr == "" {
		return Config{}, errors.New("HTTP_ADDR, DATABASE_URL and REDIS_ADDR must not be empty")
	}
	return cfg, nil
}

func value(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
