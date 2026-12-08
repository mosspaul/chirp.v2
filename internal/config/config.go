package config

import (
	"fmt"
	"os"
)

type Config struct {
	Addr	string
	DatabaseURL string
	Env		string // "dev", "prod"
}

func Load() (Config, error) {
	c:=Config{
		Addr:	getenv("ADDR", ":8080"),
		DatabaseURL: os.Getenv("DATABASE_URL"),
		Env: getenv("APP_ENV", "dev"),
	}

	if c.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	return c, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}