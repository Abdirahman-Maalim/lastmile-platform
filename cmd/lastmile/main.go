// Command lastmile is the platform's single binary.
//
//	lastmile serve     run the API and background workers
//	lastmile migrate   apply database migrations and exit
//	lastmile version   print the version
//
// Admin commands are listed by running lastmile with no arguments.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/app"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/config"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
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
		log.Info("starting", "version", app.Version, "env", cfg.Env)
		return a.Run(ctx, a.PublicHandler(nil))
	default:
		return usage()
	}
}
