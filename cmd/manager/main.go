package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"aura-mngr/internal/config"
	"aura-mngr/internal/logger"
	"aura-mngr/internal/repository"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[FATAL] invalid configuration: %v\n", err)
		os.Exit(1)
	}

	logger.Setup(cfg.LogLevel)
	slog.Info("configuration loaded",
		slog.String("namespace", cfg.Namespace),
		slog.Int("gpu_slots", cfg.GPUSlots),
		slog.String("placement_strategy", cfg.PlacementStrategy),
		slog.String("kit_cache_mode", cfg.KitCacheMode),
	)

	ctx := context.Background()
	pool, err := repository.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("failed to open database", slog.Any("error", err))
		os.Exit(1)
	}
	defer pool.Close()
	if err := repository.Migrate(ctx, pool); err != nil {
		slog.Error("failed to migrate database", slog.Any("error", err))
		os.Exit(1)
	}
	slog.Info("database ready")

	slog.Info("manager started", slog.Int("port", 8080))
	if err := http.ListenAndServe(":8080", http.NewServeMux()); err != nil {
		slog.Error("manager startup failed", slog.Any("error", err))
		os.Exit(1)
	}
}
