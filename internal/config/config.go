// Package config reads all settings from environment variables, so the
// same binary runs unchanged in any container. Every secret can also be
// read from a file by adding _FILE to its name (for Docker secrets).
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the full set of runtime settings.
type Config struct {
	Env            string // "production" (default) or "development"
	DatabaseURL    string // runtime role, for serve and admin commands
	MigrationURL   string // owner role, for migrate only
	AppRole        string // runtime role name, granted privileges by migrate
	ListenAddr     string // public API: probes, clients, platforms
	InternalAddr   string // metrics and readiness; keep off the internet
	DataKey        []byte // 32-byte master key for field encryption
	TrustedProxies []netip.Prefix
	LogLevel       slog.Level

	SMTP       SMTP
	OwnerEmail string // receives network and probe incident emails

	// Worker timings.
	SchedulerEvery time.Duration
	MatcherEvery   time.Duration
	NotifyEvery    time.Duration
	RetentionEvery time.Duration

	// Limits.
	APIRatePerMinute   int
	ProbeRatePerMinute int
	ProbeEventsPerMin  int
	RawRetentionDays   int
}

// SMTP settings. Email alerts are off when Host is empty.
type SMTP struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
}

// Development reports whether development-only behaviour is allowed.
func (c Config) Development() bool { return c.Env == "development" }

// Load reads the configuration and validates it.
func Load() (Config, error) {
	var errs []error
	get := func(name, def string) string {
		if v, ok := os.LookupEnv(name); ok && v != "" {
			return v
		}
		return def
	}
	secret := func(name string) string {
		if path := os.Getenv(name + "_FILE"); path != "" {
			b, err := os.ReadFile(path) //nolint:gosec // the path is set by the operator, not by a request
			if err != nil {
				errs = append(errs, fmt.Errorf("%s_FILE: %w", name, err))
				return ""
			}
			return strings.TrimSpace(string(b))
		}
		return os.Getenv(name)
	}
	duration := func(name string, def time.Duration) time.Duration {
		v := get(name, "")
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s: must be a positive duration like 10s", name))
			return def
		}
		return d
	}
	integer := func(name string, def, lo, hi int) int {
		v := get(name, "")
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			errs = append(errs, fmt.Errorf("%s: must be a whole number from %d to %d", name, lo, hi))
			return def
		}
		return n
	}

	c := Config{
		Env:                get("LASTMILE_ENV", "production"),
		DatabaseURL:        secret("LASTMILE_DATABASE_URL"),
		MigrationURL:       secret("LASTMILE_MIGRATION_DATABASE_URL"),
		AppRole:            get("LASTMILE_APP_ROLE", "lastmile_app"),
		ListenAddr:         get("LASTMILE_LISTEN_ADDR", ":8080"),
		InternalAddr:       get("LASTMILE_INTERNAL_ADDR", "127.0.0.1:9090"),
		SchedulerEvery:     duration("LASTMILE_SCHEDULER_EVERY", 5*time.Second),
		MatcherEvery:       duration("LASTMILE_MATCHER_EVERY", 5*time.Second),
		NotifyEvery:        duration("LASTMILE_NOTIFY_EVERY", 5*time.Second),
		RetentionEvery:     duration("LASTMILE_RETENTION_EVERY", time.Hour),
		APIRatePerMinute:   integer("LASTMILE_API_RATE_PER_MINUTE", 120, 1, 100000),
		ProbeRatePerMinute: integer("LASTMILE_PROBE_RATE_PER_MINUTE", 240, 1, 100000),
		ProbeEventsPerMin:  integer("LASTMILE_PROBE_EVENTS_PER_MINUTE", 600, 10, 100000),
		RawRetentionDays:   integer("LASTMILE_RAW_RETENTION_DAYS", 90, 7, 3650),
		OwnerEmail:         get("LASTMILE_OWNER_EMAIL", ""),
		SMTP: SMTP{
			Host:     get("LASTMILE_SMTP_HOST", ""),
			Port:     integer("LASTMILE_SMTP_PORT", 587, 1, 65535),
			Username: get("LASTMILE_SMTP_USERNAME", ""),
			Password: secret("LASTMILE_SMTP_PASSWORD"),
			From:     get("LASTMILE_SMTP_FROM", ""),
		},
	}

	if c.Env != "production" && c.Env != "development" {
		errs = append(errs, errors.New("LASTMILE_ENV: must be production or development"))
	}
	if c.ListenAddr == c.InternalAddr {
		errs = append(errs, errors.New("LASTMILE_INTERNAL_ADDR must differ from LASTMILE_LISTEN_ADDR: metrics must not be public"))
	}

	if raw := secret("LASTMILE_DATA_KEY"); raw == "" {
		errs = append(errs, errors.New("LASTMILE_DATA_KEY: required (32 random bytes, base64; generate with: openssl rand -base64 32)"))
	} else if key, err := base64.StdEncoding.DecodeString(raw); err != nil || len(key) != 32 {
		errs = append(errs, errors.New("LASTMILE_DATA_KEY: must be 32 bytes encoded as base64"))
	} else {
		c.DataKey = key
	}

	for _, s := range strings.Split(get("LASTMILE_TRUSTED_PROXIES", ""), ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("LASTMILE_TRUSTED_PROXIES: %q is not a CIDR range", s))
			continue
		}
		c.TrustedProxies = append(c.TrustedProxies, p.Masked())
	}

	if err := c.LogLevel.UnmarshalText([]byte(get("LASTMILE_LOG_LEVEL", "info"))); err != nil {
		errs = append(errs, errors.New("LASTMILE_LOG_LEVEL: must be debug, info, warn or error"))
	}

	if c.SMTP.Host != "" && c.SMTP.From == "" {
		errs = append(errs, errors.New("LASTMILE_SMTP_FROM: required when LASTMILE_SMTP_HOST is set"))
	}

	return c, errors.Join(errs...)
}
