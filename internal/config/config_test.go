package config

import (
	"strings"
	"testing"
	"time"
)

// required — минимальное окружение, с которым конфигурация валидна.
func required() map[string]string {
	return map[string]string{
		"S3_ENDPOINT":   "http://seaweedfs-s3.aura:8333",
		"S3_ACCESS_KEY": "aura",
		"S3_SECRET_KEY": "s3cret",
		"DATABASE_URL":  "postgres://aura@postgres.aura:5432/aura",
		"JWT_SECRET":    "jwt",
	}
}

func env(overrides map[string]string) func(string) string {
	m := required()
	for k, v := range overrides {
		m[k] = v
	}
	return func(k string) string { return m[k] }
}

func TestLoad_defaults(t *testing.T) {
	cfg, err := load(env(nil))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := Config{
		Namespace:         "aura",
		LogLevel:          "info",
		IsaacSimImage:     "nvcr.io/nvidia/isaac-sim:5.1.0",
		IsaacSimVersion:   "5.1.0",
		IsaacLabImage:     "nvcr.io/nvidia/isaac-lab:2.3.2",
		RcloneImage:       "rclone/rclone:1.75.2",
		IsaacSimUID:       1234,
		GPUSlots:          4,
		PlacementStrategy: "least-loaded",
		KitCacheMode:      "per-gpu",
		ReservationTTL:    10 * time.Minute,
		S3Endpoint:        "http://seaweedfs-s3.aura:8333",
		S3PublicEndpoint:  "http://seaweedfs-s3.aura:8333",
		S3AccessKey:       "aura",
		S3SecretKey:       "s3cret",
		DatabaseURL:       "postgres://aura@postgres.aura:5432/aura",
		JWTSecret:         "jwt",
	}
	if *cfg != want {
		t.Errorf("load() =\n%+v\nwant\n%+v", *cfg, want)
	}
}

func TestLoad_overrides(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"NAMESPACE":          "aura-dev",
		"KUBECONFIG":         "/home/dev/.kube/aura",
		"ISAAC_LAB_IMAGE":    "registry.local/isaac-lab:2.3.1",
		"ISAAC_SIM_UID":      "1000",
		"GPU_SLOTS":          "2",
		"KIT_CACHE_MODE":     "per-instance",
		"RESERVATION_TTL":    "90s",
		"ADMIN_PASSWORD":     "admin",
		"S3_PUBLIC_ENDPOINT": "http://100.120.128.103:30333",
	}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Namespace != "aura-dev" || cfg.Kubeconfig != "/home/dev/.kube/aura" || cfg.IsaacLabImage != "registry.local/isaac-lab:2.3.1" ||
		cfg.IsaacSimUID != 1000 || cfg.GPUSlots != 2 || cfg.KitCacheMode != "per-instance" ||
		cfg.ReservationTTL != 90*time.Second || cfg.AdminPassword != "admin" ||
		cfg.S3PublicEndpoint != "http://100.120.128.103:30333" {
		t.Errorf("overrides not applied: %+v", *cfg)
	}
}

func TestLoad_invalid(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"zero slots", map[string]string{"GPU_SLOTS": "0"}, "GPU_SLOTS must be a positive integer"},
		{"non-numeric slots", map[string]string{"GPU_SLOTS": "four"}, "GPU_SLOTS must be a positive integer"},
		{"negative uid", map[string]string{"ISAAC_SIM_UID": "-1"}, "ISAAC_SIM_UID must be a positive integer"},
		{"version with v", map[string]string{"ISAAC_SIM_VERSION": "v5.1"}, "ISAAC_SIM_VERSION must look like"},
		{"version without minor", map[string]string{"ISAAC_SIM_VERSION": "5"}, "ISAAC_SIM_VERSION must look like"},
		{"bad ttl", map[string]string{"RESERVATION_TTL": "ten minutes"}, "RESERVATION_TTL must be a positive duration"},
		{"zero ttl", map[string]string{"RESERVATION_TTL": "0s"}, "RESERVATION_TTL must be a positive duration"},
		{"unknown strategy", map[string]string{"PLACEMENT_STRATEGY": "round-robin"}, "PLACEMENT_STRATEGY: unknown placement strategy"},
		{"unknown cache mode", map[string]string{"KIT_CACHE_MODE": "shared"}, "KIT_CACHE_MODE must be"},
		{"missing database", map[string]string{"DATABASE_URL": ""}, "DATABASE_URL is required"},
		{"missing jwt secret", map[string]string{"JWT_SECRET": "  "}, "JWT_SECRET is required"},
		{"missing s3 key", map[string]string{"S3_SECRET_KEY": ""}, "S3_SECRET_KEY is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(env(tt.env))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("load() error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoad_reportsAllErrors(t *testing.T) {
	_, err := load(func(string) string { return "" })
	if err == nil {
		t.Fatal("load() with empty environment = nil error")
	}
	for _, name := range []string{"S3_ENDPOINT", "S3_ACCESS_KEY", "S3_SECRET_KEY", "DATABASE_URL", "JWT_SECRET"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not mention %s", err, name)
		}
	}
}
