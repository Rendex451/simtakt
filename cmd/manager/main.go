package main

import (
	"log/slog"
	"net/http"
	"os"

	"aura-mngr/internal/logger"
)

func main() {
	logger.Setup(os.Getenv("LOG_LEVEL"))

	slog.Info("manager started", slog.Int("port", 8080))
	if err := http.ListenAndServe(":8080", http.NewServeMux()); err != nil {
		slog.Error("manager startup failed", slog.Any("error", err))
		os.Exit(1)
	}
}
