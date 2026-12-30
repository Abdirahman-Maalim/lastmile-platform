package engine_test

import (
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// realTime sets the plans up as in production: a client test every 10
// minutes, regular self-tests only every 2 hours.
func (w *world) realTime() {
	w.enableSelfTests()
	w.raw.Exec(`UPDATE test_plans SET interval_seconds = 600, timeout_seconds = 300 WHERE kind = 'client'`)
	w.raw.Exec(`UPDATE test_plans SET interval_seconds = 7200, next_run_at = $1 WHERE kind = 'self'`, w.clock().Add(2*time.Hour))
}

// live runs the whole system for d in 10-second steps. The network carries
// our phones' self-tests only if networkUp.
func (w *world) live(d time.Duration, networkUp bool) {
	w.t.Helper()
	for end := w.clock().Add(d); w.clock().Before(end); {
		w.advance(10 * time.Second)
		w.heartbeats("safaricom", "airtel")
		w.must(w.eng.Schedule(w.ctx))
		w.must(w.eng.Trigger(w.ctx))
		w.phonesDoSelfTests(networkUp)
		w.must(w.eng.Match(w.ctx))
		w.must(w.eng.Classify(w.ctx))
	}
}

func (w *world) selfTests() int {
	return w.raw.Count(`SELECT count(*) FROM test_runs r JOIN test_plans p ON p.id = r.plan_id WHERE p.kind = 'self'`)
}

func (w *world) classified(class string) int {
	return w.raw.Count(`SELECT count(*) FROM test_runs WHERE client_id = $1 AND classification = $2`, w.client, class)
}

// Nothing is late: no extra self-tests are sent.
func TestNoFreshSelfTestsWhileAllIsWell(t *testing.T) {
	w := newWorld(t)
	w.realTime()
	w.live(time.Hour, true)
	if n := w.selfTests(); n != 0 {
		t.Fatalf("%d self-tests in a quiet hour, want 0", n)
	}
}

// A provider's route fails right after a long quiet time: the very first
// failure already has fresh proof, the client is alerted after the third,
// and a long problem does not make our phones send without end.
func TestFreshSelfTestsProveAProviderFault(t *testing.T) {
	w := newWorld(t)
	w.realTime()
	w.setMode("silent")
	w.live(9*time.Minute, true)
	if n := w.selfTests(); n != 2 {
		t.Fatalf("%d self-tests after the first late message, want 2", n)
	}
	if w.classified("client") != 1 {
		t.Fatalf("first failure not judged from fresh self-tests: %+v", w.clientRuns())
	}
	if len(w.openIncidents()) != 0 {
		t.Fatal("alerted after one failure")
	}
	w.live(21*time.Minute, true)
	if open := w.openIncidents(); len(open) != 1 || open[0].Scope != "client" {
		t.Fatalf("after 30 minutes: %+v", open)
	}
	before := w.selfTests()
	w.live(2*time.Hour, true)
	if perHour := (w.selfTests() - before) / 2; perHour > 8 {
		t.Fatalf("%d self-tests an hour during a known problem, want at most 8", perHour)
	}
	if n := w.classified("unknown") + w.classified("network"); n != 0 {
		t.Fatalf("%d failures of a known provider problem were not judged as the client's", n)
	}
}

// The network itself fails: the client is never blamed, even though the
// last regular self-test was fine, and we notice when it works again.
func TestFreshSelfTestsClearTheClientOfANetworkFault(t *testing.T) {
	w := newWorld(t)
	w.realTime()
	w.setMode("silent")
	w.live(70*time.Minute, false)
	if n := w.classified("client"); n != 0 {
		t.Fatalf("client blamed %d times for a network fault", n)
	}
	if w.classified("network") < 3 {
		t.Fatalf("network fault not recognised: %+v", w.clientRuns())
	}
	open := w.openIncidents()
	if len(open) != 1 || open[0].Scope != "network" || open[0].Network != "safaricom" {
		t.Fatalf("open incidents: %+v", open)
	}
	w.setMode("deliver")
	w.live(40*time.Minute, true)
	if open := w.openIncidents(); len(open) != 0 {
		t.Fatalf("network incident still open 40 minutes after recovery: %+v", open)
	}
}

// Our phones never send the self-tests: the run is still judged in the end,
// as unknown, and nobody is alerted.
func TestRunIsJudgedWhenSelfTestsNeverCome(t *testing.T) {
	w := newWorld(t)
	w.realTime()
	w.raw.Exec(`UPDATE test_plans SET interval_seconds = 86400 WHERE kind = 'client'`)
	w.setMode("silent")
	for i := 0; i < 180; i++ {
		w.advance(10 * time.Second)
		w.heartbeats("safaricom", "airtel")
		w.must(w.eng.Schedule(w.ctx))
		w.must(w.eng.Trigger(w.ctx))
		w.must(w.eng.Match(w.ctx))
		w.must(w.eng.Classify(w.ctx))
	}
	rs := w.clientRuns()
	if len(rs) != 1 || rs[0].Status != store.RunMissing || rs[0].Classification != "unknown" {
		t.Fatalf("runs: %+v", rs)
	}
}
