package app

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/config"
)

func testApp(t *testing.T) *App {
	t.Helper()
	a, err := New(config.Config{DataKey: make([]byte, 32)}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestMetricsAreNotPublic(t *testing.T) {
	h := testApp(t).PublicHandler(nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/metrics on the public listener returned %d", rec.Code)
	}
}

func TestPublicHealthAndHeaders(t *testing.T) {
	h := testApp(t).PublicHandler(nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Fatalf("healthz: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("security headers missing")
	}
}

func TestInternalServesMetrics(t *testing.T) {
	h := testApp(t).InternalHandler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "lastmile_worker_runs_total") {
		t.Fatalf("metrics: %d", rec.Code)
	}
}
