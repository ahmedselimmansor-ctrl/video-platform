// Package config loads service configuration from the environment.
//
// Every service reads the same variable names for the same concepts, so an
// operator who has debugged one service can debug all of them. Values are read
// once at startup and never re-read: a config change is a restart, which keeps
// behaviour reproducible from the pod spec alone.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Base is the configuration every service has.
type Base struct {
	ServiceName string
	Env         string // dev | staging | prod
	HTTPPort    int
	GRPCPort    int
	LogLevel    string
	LogFormat   string // json | text

	// Shared infrastructure.
	DatabaseURL string
	RedisURL    string

	// GCP.
	ProjectID string
	Region    string

	// Deadlines applied to outbound calls when a caller supplies none.
	DefaultTimeout time.Duration
	ShutdownGrace  time.Duration
}

// LoadBase reads the common settings. serviceName is used for logging, metrics,
// and tracing, and must match the Kubernetes deployment name.
func LoadBase(serviceName string) (Base, error) {
	b := Base{
		ServiceName:    serviceName,
		Env:            String("ENV", "dev"),
		LogLevel:       String("LOG_LEVEL", "info"),
		LogFormat:      String("LOG_FORMAT", "json"),
		DatabaseURL:    String("DATABASE_URL", ""),
		RedisURL:       String("REDIS_URL", "redis://localhost:6379"),
		ProjectID:      String("GCP_PROJECT_ID", ""),
		Region:         String("GCP_REGION", "us-central1"),
		DefaultTimeout: Duration("DEFAULT_TIMEOUT", 5*time.Second),
		ShutdownGrace:  Duration("SHUTDOWN_GRACE", 30*time.Second),
	}

	var err error
	if b.HTTPPort, err = Int("HTTP_PORT", 8080); err != nil {
		return b, err
	}
	if b.GRPCPort, err = Int("GRPC_PORT", 9090); err != nil {
		return b, err
	}
	return b, nil
}

func (b Base) IsProd() bool { return b.Env == "prod" }

// String reads a variable, falling back to def when unset or empty.
func String(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// MustString fails startup when a required variable is missing. Failing at
// startup is deliberate: a service that boots with a missing dependency URL and
// discovers it on the first request fails a user instead of a deploy.
func MustString(key string) (string, error) {
	v := os.Getenv(key)
	if v == "" {
		return "", fmt.Errorf("required environment variable %s is not set", key)
	}
	return v, nil
}

func Int(key string, def int) (int, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer: %w", key, raw, err)
	}
	return v, nil
}

func Int64(key string, def int64) (int64, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || raw == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer: %w", key, raw, err)
	}
	return v, nil
}

func Bool(key string, def bool) bool {
	raw, ok := os.LookupEnv(key)
	if !ok || raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return def
	}
	return v
}

// Duration accepts Go duration syntax ("30s", "5m").
func Duration(key string, def time.Duration) time.Duration {
	raw, ok := os.LookupEnv(key)
	if !ok || raw == "" {
		return def
	}
	v, err := time.ParseDuration(raw)
	if err != nil {
		return def
	}
	return v
}

// StringSlice reads a comma-separated list, trimming whitespace and dropping
// empty entries.
func StringSlice(key string, def []string) []string {
	raw, ok := os.LookupEnv(key)
	if !ok || raw == "" {
		return def
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}
