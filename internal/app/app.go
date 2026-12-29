// Package app wires the configuration, store, HTTP routes and background
// workers into one running service.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/config"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Version is set at build time with -ldflags "-X .../internal/app.Version=...".
var Version = "dev"

// App is the running service.
type App struct {
	Cfg     config.Config
	Log     *slog.Logger
	DB      *store.DB
	Keys    *secure.Keys
	Metrics *metrics.Registry
	IPs     httpx.IPResolver

	workers    []Worker
	workerRuns *metrics.Counter
}

// Worker is a background loop that runs until its context ends.
type Worker struct {
	Name  string
	Every time.Duration
	Run   func(ctx context.Context) error
}

// New builds the service from its parts.
func New(cfg config.Config, log *slog.Logger, db *store.DB) (*App, error) {
	keys, err := secure.NewKeys(cfg.DataKey)
	if err != nil {
		return nil, err
	}
	reg := metrics.New()
	return &App{
		Cfg:        cfg,
		Log:        log,
		DB:         db,
		Keys:       keys,
		Metrics:    reg,
		IPs:        httpx.IPResolver{Trusted: cfg.TrustedProxies},
		workerRuns: reg.NewCounter("lastmile_worker_runs_total", "Background worker runs by result.", "worker", "result"),
	}, nil
}

// AddWorker registers a background loop.
func (a *App) AddWorker(w Worker) { a.workers = append(a.workers, w) }

// PublicHandler serves the internet-facing API.
func (a *App) PublicHandler(routes func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	if routes != nil {
		routes(mux)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteError(w, http.StatusNotFound, "not found")
	})
	var h http.Handler = mux
	h = httpx.SecurityHeaders(h)
	h = httpx.Recover(a.Log, h)
	h = httpx.AccessLog(a.Log, a.IPs, h)
	return h
}

// InternalHandler serves metrics and readiness. It must not be exposed to
// the internet.
func (a *App) InternalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", a.Metrics.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := a.DB.Ping(ctx); err != nil {
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "database unavailable"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ready", "version": Version})
	})
	return mux
}

// Run serves both listeners and runs the workers until ctx is cancelled,
// then shuts down gracefully.
func (a *App) Run(ctx context.Context, public http.Handler) error {
	servers := []*http.Server{
		newServer(a.Cfg.ListenAddr, public),
		newServer(a.Cfg.InternalAddr, a.InternalHandler()),
	}
	errCh := make(chan error, len(servers))
	for _, s := range servers {
		a.Log.Info("listening", "addr", s.Addr)
		go func(s *http.Server) {
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(s)
	}

	workerCtx, stopWorkers := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for _, w := range a.workers {
		wg.Add(1)
		go func(w Worker) {
			defer wg.Done()
			a.loop(workerCtx, w)
		}(w)
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errCh:
	}

	a.Log.Info("shutting down")
	stopWorkers()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdownCtx)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-shutdownCtx.Done():
		a.Log.Error("workers did not stop in time; exiting anyway")
	}
	return runErr
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
}

// loop runs a worker on its interval. A failing run is logged and counted,
// and never stops the loop or the server.
func (a *App) loop(ctx context.Context, w Worker) {
	runs := a.workerRuns
	t := time.NewTicker(w.Every)
	defer t.Stop()
	for {
		start := time.Now()
		err := safeRun(ctx, w.Run)
		switch {
		case err == nil:
			runs.Inc(w.Name, "ok")
		case ctx.Err() != nil:
			return
		default:
			runs.Inc(w.Name, "error")
			a.Log.Error("worker run failed", "worker", w.Name, "err", err, "ms", time.Since(start).Milliseconds())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func safeRun(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("worker panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return fn(ctx)
}
