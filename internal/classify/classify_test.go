package classify

import "testing"

func TestDecisionTable(t *testing.T) {
	r := DefaultRules
	cases := []struct {
		name string
		in   Inputs
		want Class
	}{
		{"delivered", Inputs{Outcome: Delivered, ProbeHealthy: true}, OK},
		{"delivered even if probe flaky later", Inputs{Outcome: Delivered}, OK},
		{"probe down beats everything", Inputs{Outcome: Missing, SelfTestsTotal: 5, SelfTestsFailed: 0}, Probe},
		{"client endpoint error", Inputs{Outcome: TriggerFailed, ProbeHealthy: true, TriggerStatus: 503}, Client},
		{"client endpoint misconfigured", Inputs{Outcome: TriggerFailed, ProbeHealthy: true, TriggerBadConfig: true}, Client},
		{"failed to start for no known reason", Inputs{Outcome: TriggerFailed, ProbeHealthy: true}, Unknown},
		{"no answer could be our network", Inputs{Outcome: TriggerFailed, ProbeHealthy: true, TriggerUnreachable: true}, Unknown},
		{"self-test send failure is ours", Inputs{Outcome: TriggerFailed, ProbeHealthy: true, SelfTest: true}, Probe},
		{"failed self-test means network", Inputs{Outcome: Missing, ProbeHealthy: true, SelfTest: true}, Network},
		{"not enough evidence", Inputs{Outcome: Missing, ProbeHealthy: true, SelfTestsTotal: 1}, Unknown},
		{"one flaky self-test of two blames no one", Inputs{Outcome: Missing, ProbeHealthy: true, SelfTestsTotal: 2, SelfTestsFailed: 1}, Unknown},
		{"two of two failed is the network", Inputs{Outcome: Missing, ProbeHealthy: true, SelfTestsTotal: 2, SelfTestsFailed: 2}, Network},
		{"one of three failed still points at the client", Inputs{Outcome: Missing, ProbeHealthy: true, SelfTestsTotal: 3, SelfTestsFailed: 1}, Client},
		{"network down", Inputs{Outcome: Missing, ProbeHealthy: true, SelfTestsTotal: 4, SelfTestsFailed: 2}, Network},
		{"client route", Inputs{Outcome: Late, ProbeHealthy: true, SelfTestsTotal: 4, SelfTestsFailed: 1}, Client},
	}
	for _, c := range cases {
		d := r.Decide(c.in)
		if d.Class != c.want {
			t.Errorf("%s: got %s (%s), want %s", c.name, d.Class, d.Reason, c.want)
		}
		if d.Reason == "" || d.Inputs != c.in {
			t.Errorf("%s: decision must carry its reason and inputs", c.name)
		}
	}
}
