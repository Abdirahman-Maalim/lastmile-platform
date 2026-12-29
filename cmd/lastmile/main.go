// Command lastmile is the platform's single binary.
//
//	lastmile serve     run the API and background workers
//	lastmile migrate   apply database migrations and exit
//	lastmile admin     operator commands (clients, keys, probes, SIMs)
//	lastmile report    a client's monthly delivery report
//	lastmile healthcheck  exit 0 if the running server is ready (for Docker)
//	lastmile version   print the version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/admin"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/api"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/app"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/config"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/engine"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/ingest"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/notify"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/report"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/retention"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/terms"
	"github.com/Abdirahman-Maalim/lastmile-platform/migrations"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() error {
	fmt.Fprint(os.Stderr, `usage: lastmile <command>

commands:
  serve      run the API and background workers
  migrate    apply database migrations and exit
  admin      operator commands (run "lastmile admin" to list them)
  report     a client's monthly report: report --client ID [--month 2026-12] [--format text|html]
  healthcheck  exit 0 if the server on this machine is ready (used by Docker)
  version    print the version
`)
	return fmt.Errorf("no command given")
}

func run(args []string) error {
	if len(args) == 0 {
		return usage()
	}
	if args[0] == "version" {
		fmt.Println(app.Version)
		return nil
	}
	if args[0] == "healthcheck" {
		return healthcheck(args[1:])
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("configuration:\n%w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if args[0] == "migrate" {
		if cfg.MigrationURL == "" {
			return fmt.Errorf("LASTMILE_MIGRATION_DATABASE_URL is required for migrate (the owner role)")
		}
		owner, err := store.OpenOwner(ctx, cfg.MigrationURL)
		if err != nil {
			return err
		}
		defer func() { _ = owner.Close() }()
		applied, err := owner.Migrate(ctx, migrations.FS, cfg.AppRole)
		if err != nil {
			return err
		}
		log.Info("migrations applied", "count", len(applied), "versions", applied, "runtime_role", cfg.AppRole)
		return nil
	}

	if cfg.DatabaseURL == "" {
		return fmt.Errorf("LASTMILE_DATABASE_URL is required (the runtime role)")
	}
	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := db.CheckMigrated(ctx, migrations.FS); err != nil {
		return err
	}

	switch args[0] {
	case "serve":
		if cfg.Development() {
			log.Warn("running in development mode: private addresses and plain http are allowed for outbound calls")
		}
		a, err := app.New(cfg, log, db)
		if err != nil {
			return err
		}
		if len(cfg.TrustedProxies) == 0 && !cfg.Development() {
			log.Warn("LASTMILE_TRUSTED_PROXIES is not set: behind a proxy or tunnel every caller shares one address, so one caller's failed logins would lock out all of them")
		}
		guard := netguard.Options{AllowPrivate: cfg.Development()}
		var mailer notify.Mailer
		if cfg.SMTP.Host != "" {
			mailer = notify.SMTP{Host: cfg.SMTP.Host, Port: cfg.SMTP.Port, Username: cfg.SMTP.Username,
				Password: cfg.SMTP.Password, From: cfg.SMTP.From}
		} else {
			log.Warn("email is not configured (LASTMILE_SMTP_HOST): alerts go by webhook only")
		}
		notifier := notify.New(db, a.Keys, log, a.Metrics, guard, mailer, cfg.OwnerEmail)
		probes := ingest.New(db, a.Keys, log, a.Metrics, a.IPs, cfg.ProbeRatePerMinute, cfg.ProbeEventsPerMin)
		probes.OnSMS = append(probes.OnSMS, notifier.ForwardHosted)
		clients := api.New(db, a.Keys, log, a.Metrics, a.IPs, guard, terms.Version, cfg.APIRatePerMinute)
		eng := engine.New(db, a.Keys, log, a.Metrics, guard, terms.Version, engine.Settings{StartupGrace: 2 * time.Minute})
		a.AddWorker(app.Worker{Name: "schedule", Every: cfg.SchedulerEvery, Run: eng.Schedule})
		a.AddWorker(app.Worker{Name: "trigger", Every: cfg.SchedulerEvery, Run: eng.Trigger})
		a.AddWorker(app.Worker{Name: "match", Every: cfg.MatcherEvery, Run: eng.Match})
		a.AddWorker(app.Worker{Name: "classify", Every: cfg.MatcherEvery, Run: eng.Classify})
		a.AddWorker(app.Worker{Name: "probe_health", Every: 30 * time.Second, Run: eng.ProbeHealth})
		a.AddWorker(app.Worker{Name: "announce", Every: cfg.NotifyEvery, Run: notifier.Announce})
		a.AddWorker(app.Worker{Name: "webhooks", Every: cfg.NotifyEvery, Run: notifier.DeliverWebhooks})
		a.AddWorker(app.Worker{Name: "emails", Every: cfg.NotifyEvery, Run: notifier.DeliverEmails})
		ret := retention.New(db, log, a.Metrics, retention.Settings{RawDays: cfg.RawRetentionDays})
		a.AddWorker(app.Worker{Name: "retention", Every: cfg.RetentionEvery, Run: ret.Run})
		log.Info("starting", "version", app.Version, "env", cfg.Env)
		return a.Run(ctx, a.PublicHandler(func(mux *http.ServeMux) {
			probes.Routes(mux)
			clients.Routes(mux)
		}))
	case "report":
		fs := flag.NewFlagSet("report", flag.ContinueOnError)
		client := fs.String("client", "", "client ID")
		month := fs.String("month", time.Now().In(time.FixedZone("EAT", 3*3600)).Format("2006-01"), "month, like 2026-12")
		format := fs.String("format", "text", "text or html")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *client == "" || (*format != "text" && *format != "html") {
			return fmt.Errorf("usage: lastmile report --client ID [--month 2026-12] [--format text|html]")
		}
		r, err := report.Build(ctx, db, *client, *month, time.Now())
		if err != nil {
			return err
		}
		if *format == "html" {
			return r.HTML(os.Stdout)
		}
		return r.Text(os.Stdout)
	case "admin":
		keys, err := secure.NewKeys(cfg.DataKey)
		if err != nil {
			return err
		}
		actor := os.Getenv("LASTMILE_ADMIN_ACTOR")
		if actor == "" {
			actor = "admin-cli"
		}
		err = admin.Run(ctx, admin.Env{DB: db, Keys: keys, Out: os.Stdout, Actor: actor,
			Guard: netguard.Options{AllowPrivate: cfg.Development()}}, args[1:])
		if errors.Is(err, admin.ErrUsage) {
			fmt.Fprint(os.Stderr, admin.Usage())
		}
		return err
	default:
		return usage()
	}
}

// healthcheck asks the running server's internal port whether it is ready
// (database reachable). It needs no configuration, so the distroless image
// can use it as its Docker health check.
func healthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	url := fs.String("url", "http://127.0.0.1:9090/readyz", "readiness URL")
	timeout := fs.Duration("timeout", 3*time.Second, "how long to wait")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, *url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("not ready: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("not ready: %s", resp.Status)
	}
	return nil
}
