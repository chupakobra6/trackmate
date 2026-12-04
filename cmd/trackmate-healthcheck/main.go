package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/igor/trackmate/internal/config"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.StartupReadyFile != "" {
		info, err := os.Stat(cfg.StartupReadyFile)
		if err != nil {
			return fmt.Errorf("startup not ready: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("startup readiness path must be a regular file")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	return pool.Ping(ctx)
}
