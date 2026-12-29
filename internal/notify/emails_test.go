package notify

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/classify"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

func TestClientEmailsExplainThemselves(t *testing.T) {
	at := time.Date(2026, 12, 29, 6, 41, 0, 0, time.UTC)
	end := at.Add(50 * time.Minute)
	incident := func(event string, in classify.Inputs, extra map[string]any) (string, string) {
		d := classify.DefaultRules.Decide(in)
		if d.Class != classify.Client {
			t.Fatalf("not a client problem: %+v", d)
		}
		b, _ := json.Marshal(d)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		for k, v := range extra {
			m[k] = v
		}
		b, _ = json.Marshal(m)
		n := store.IncidentNotice{Event: event, PlanName: "Login OTP"}
		n.ID, n.Scope, n.Network, n.ClassifierInputs = "ref-1", "client", "airtel", b
		n.Cause = "3 tests in a row failed on airtel: " + d.Reason
		info := IncidentInfo{Cause: n.Cause, StartedAt: at}
		if event == "incident.closed" {
			info.EndedAt = &end
		}
		return incidentEmail(n, info)
	}
	alert := func(kind string, runs, sender, text int) (string, string) {
		a := store.AlertNotice{PlanName: "Login OTP"}
		a.ID, a.Kind, a.Network, a.Runs, a.SenderChanged, a.TextChanged, a.FirstAt, a.LastAt = "ref-2", kind, "airtel", runs, sender, text, at, end
		return alertEmail(a)
	}
	missing := classify.Inputs{Outcome: classify.Missing, ProbeHealthy: true, SelfTestsTotal: 2}
	late := classify.Inputs{Outcome: classify.Late, ProbeHealthy: true, SelfTestsTotal: 3, SelfTestsFailed: 1}

	cases := []struct {
		name string
		make func() (string, string)
		want []string
		not  []string
	}{
		{"missing", func() (string, string) { return incident("incident.opened", missing, nil) },
			[]string{"codes are not arriving on Airtel", "The last 3 tests", "network looks fine", "Ask your SMS provider", "did not get them."}, nil},
		{"late", func() (string, string) { return incident("incident.opened", late, nil) },
			[]string{"codes are arriving late on Airtel", "Most of the messages our own phones", "got them late"}, []string{"never reached"}},
		{"endpoint error", func() (string, string) {
			return incident("incident.opened", classify.Inputs{Outcome: classify.TriggerFailed, ProbeHealthy: true, TriggerStatus: 503}, nil)
		}, []string{"your system is returning an error", "HTTP 503", "technical team"}, []string{"Ask your SMS provider"}},
		{"bad address", func() (string, string) {
			return incident("incident.opened", classify.Inputs{Outcome: classify.TriggerFailed, ProbeHealthy: true, TriggerBadConfig: true}, nil)
		}, []string{"cannot use the address", "Check the address"}, []string{"Ask your SMS provider"}},
		{"fixed", func() (string, string) { return incident("incident.closed", missing, nil) },
			[]string{"fixed, codes are arriving on Airtel again", "Closed: Tuesday 29 December 2026, 10:31 AM Kenya time"}, nil},
		{"testing stopped", func() (string, string) {
			return incident("incident.closed", missing, map[string]any{"closed_because": store.ClosedTestsStopped})
		}, []string{"no longer testing", "does not mean the problem is fixed"}, []string{"arriving on Airtel again"}},
		{"false delivery, one", func() (string, string) { return alert(store.AlertFalseDelivery, 1, 0, 0) },
			[]string{"reported 1 test message for", "never got it", "proof of delivery"}, []string{"message(s)"}},
		{"false delivery, many", func() (string, string) { return alert(store.AlertFalseDelivery, 4, 0, 0) },
			[]string{"reported 4 test messages for", "never got them"}, nil},
		{"sender changed", func() (string, string) { return alert(store.AlertContentChanged, 3, 3, 0) },
			[]string{"sender name was different: 3 test messages", "scam"}, []string{"text was different"}},
		{"text changed", func() (string, string) { return alert(store.AlertContentChanged, 3, 0, 3) },
			[]string{"text was different: 3 test messages", "test plan matches"}, []string{"sender name was different"}},
		{"both changed", func() (string, string) { return alert(store.AlertContentChanged, 4, 3, 2) },
			[]string{"sender name was different: 3", "text was different: 2"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			subject, body := c.make()
			all := subject + "\n\n" + body
			for _, w := range append(c.want, happened, todo, "WHEN", "WHY YOU ARE GETTING THIS", "Kenya time", "Reference: ref-") {
				if !strings.Contains(all, w) {
					t.Errorf("missing %q", w)
				}
			}
			for _, w := range append(c.not, "UTC", "self-test", "%!") {
				if strings.Contains(all, w) {
					t.Errorf("should not say %q", w)
				}
			}
			if testing.Verbose() || t.Failed() {
				fmt.Printf("\n######## %s\nSubject: %s\n", c.name, all)
			}
		})
	}
}

// Old or unreadable evidence must still give a sensible email.
func TestIncidentEmailWithoutEvidence(t *testing.T) {
	n := store.IncidentNotice{Event: "incident.opened", PlanName: "Login OTP"}
	n.Scope, n.Network, n.ClassifierInputs = "client", "safaricom", []byte("null")
	_, body := incidentEmail(n, IncidentInfo{StartedAt: time.Now()})
	if !strings.Contains(body, "Several tests in a row") || strings.Contains(body, "network looks fine") {
		t.Fatal(body)
	}
}
