package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExposition(t *testing.T) {
	r := New()
	c := r.NewCounter("lm_events_total", "Events.", "kind")
	g := r.NewGauge("lm_up", "Up.")
	h := r.NewHistogram("lm_delay_seconds", "Delay.", []float64{1, 5}, "network")
	c.Inc(`a"b`)
	c.Add(2, "x")
	g.Set(1)
	h.Observe(0.5, "safaricom")
	h.Observe(3, "safaricom")

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	out := rec.Body.String()
	for _, want := range []string{
		`lm_events_total{kind="a\"b"} 1`,
		`lm_events_total{kind="x"} 2`,
		"lm_up 1",
		`lm_delay_seconds_bucket{network="safaricom",le="1"} 1`,
		`lm_delay_seconds_bucket{network="safaricom",le="5"} 2`,
		`lm_delay_seconds_bucket{network="safaricom",le="+Inf"} 2`,
		`lm_delay_seconds_count{network="safaricom"} 2`,
		`lm_delay_seconds_sum{network="safaricom"} 3.5`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestDuplicatePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	r := New()
	r.NewCounter("x", "x")
	r.NewGauge("x", "x")
}
