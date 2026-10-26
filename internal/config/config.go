// Package config читает конфигурацию менеджера из переменных окружения.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Режимы кэша шейдеров (FR-045).
const (
	KitCachePerGPU      = "per-gpu"
	KitCachePerInstance = "per-instance"
)

// Стратегии размещения, которые реализует pkg/placement.
const StrategyLeastLoaded = "least-loaded"

type Config struct {
	Namespace string
	// Kubeconfig — путь к kubeconfig для запуска вне кластера; пустой —
	// ServiceAccount пода.
	Kubeconfig    string
	LogLevel      string
	IsaacSimImage string
	IsaacLabImage string
	RcloneImage   string
	// IsaacSimUID — uid пользователя образа Isaac Sim. Kubelet создаёт
	// каталоги hostPath от root, и init-контейнер передаёт этому uid кэш
	// шейдеров, иначе Isaac Sim не может в него писать.
	IsaacSimUID       int
	GPUSlots          int
	PlacementStrategy string
	KitCacheMode      string
	ReservationTTL    time.Duration

	S3Endpoint string
	// S3PublicEndpoint — адрес S3 для пользователей: на него строятся
	// presigned-ссылки. Пустой — S3Endpoint.
	S3PublicEndpoint string
	S3AccessKey      string
	S3SecretKey      string

	DatabaseURL string
	JWTSecret   string
	// AdminPassword — пароль учётки admin при старте; пустой оставляет
	// учётку нетронутой.
	AdminPassword string
}

// Load читает конфигурацию из окружения процесса.
func Load() (*Config, error) {
	return load(os.Getenv)
}

func load(getenv func(string) string) (*Config, error) {
	str := func(name, def string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return def
	}

	cfg := &Config{
		Namespace:         str("NAMESPACE", "aura"),
		Kubeconfig:        str("KUBECONFIG", ""),
		LogLevel:          str("LOG_LEVEL", "info"),
		IsaacSimImage:     str("ISAAC_SIM_IMAGE", "nvcr.io/nvidia/isaac-sim:5.1.0"),
		IsaacLabImage:     str("ISAAC_LAB_IMAGE", "nvcr.io/nvidia/isaac-lab:2.3.2"),
		RcloneImage:       str("RCLONE_IMAGE", "rclone/rclone:1.75.2"),
		PlacementStrategy: str("PLACEMENT_STRATEGY", StrategyLeastLoaded),
		KitCacheMode:      str("KIT_CACHE_MODE", KitCachePerGPU),
		S3Endpoint:        str("S3_ENDPOINT", ""),
		S3PublicEndpoint:  str("S3_PUBLIC_ENDPOINT", ""),
		S3AccessKey:       str("S3_ACCESS_KEY", ""),
		S3SecretKey:       str("S3_SECRET_KEY", ""),
		DatabaseURL:       str("DATABASE_URL", ""),
		JWTSecret:         str("JWT_SECRET", ""),
		AdminPassword:     getenv("ADMIN_PASSWORD"),
	}

	var errs []error
	positiveInt := func(name string, def int) int {
		v := str(name, "")
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive integer, got %q", name, v))
			return def
		}
		return n
	}
	cfg.IsaacSimUID = positiveInt("ISAAC_SIM_UID", 1234)
	cfg.GPUSlots = positiveInt("GPU_SLOTS", 4)

	cfg.ReservationTTL = 10 * time.Minute
	if v := str("RESERVATION_TTL", ""); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("RESERVATION_TTL must be a positive duration, got %q", v))
		} else {
			cfg.ReservationTTL = d
		}
	}

	if cfg.PlacementStrategy != StrategyLeastLoaded {
		errs = append(errs, fmt.Errorf("PLACEMENT_STRATEGY must be %q, got %q", StrategyLeastLoaded, cfg.PlacementStrategy))
	}
	if cfg.KitCacheMode != KitCachePerGPU && cfg.KitCacheMode != KitCachePerInstance {
		errs = append(errs, fmt.Errorf("KIT_CACHE_MODE must be %q or %q, got %q", KitCachePerGPU, KitCachePerInstance, cfg.KitCacheMode))
	}
	for _, req := range []struct{ name, value string }{
		{"S3_ENDPOINT", cfg.S3Endpoint},
		{"S3_ACCESS_KEY", cfg.S3AccessKey},
		{"S3_SECRET_KEY", cfg.S3SecretKey},
		{"DATABASE_URL", cfg.DatabaseURL},
		{"JWT_SECRET", cfg.JWTSecret},
	} {
		if req.value == "" {
			errs = append(errs, fmt.Errorf("%s is required", req.name))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if cfg.S3PublicEndpoint == "" {
		cfg.S3PublicEndpoint = cfg.S3Endpoint
	}
	return cfg, nil
}
