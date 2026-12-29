// Package classify decides who is at fault when a test message is late or
// missing: the client (their route or endpoint), the mobile network, or our
// own probe. Accuracy is the product, so the rules are a small, explicit
// decision table, and every decision returns the inputs it used so it can
// be stored and audited.
package classify

import "fmt"

// Class is the outcome of a classification.
type Class string

// Classes, in the order they are checked.
const (
	OK      Class = "ok"      // delivered on time
	Probe   Class = "probe"   // our phone was unhealthy; result is discarded
	Client  Class = "client"  // client's endpoint or route failed
	Network Class = "network" // the mobile network failed our own self-tests too
	Unknown Class = "unknown" // not enough evidence; never alerts a client
)

// Outcome is what happened to one test run.
type Outcome string

// Outcomes.
const (
	Delivered     Outcome = "delivered"
	Late          Outcome = "late"
	Missing       Outcome = "missing"
	TriggerFailed Outcome = "trigger_failed"
)

// Inputs are the facts available when a run finishes.
type Inputs struct {
	Outcome Outcome `json:"outcome"`
	// SelfTest is true for our own SIM-to-SIM checks.
	SelfTest bool `json:"self_test"`
	// ProbeHealthy is false when the receiving phone missed heartbeats
	// during the run's window.
	ProbeHealthy bool `json:"probe_healthy"`
	// TriggerStatus is the HTTP status from the client's endpoint (0 when
	// the trigger was not an HTTP call).
	TriggerStatus int `json:"trigger_status,omitempty"`
	// TriggerUnreachable is true when the endpoint gave no answer at all.
	// That can be our own network, so it is never blamed on the client.
	TriggerUnreachable bool `json:"trigger_unreachable,omitempty"`
	// TriggerBadConfig is true when the endpoint's address or settings are
	// not allowed or not valid.
	TriggerBadConfig bool `json:"trigger_bad_config,omitempty"`
	// Self-tests on the same network during the run's window.
	SelfTestsTotal  int `json:"self_tests_total"`
	SelfTestsFailed int `json:"self_tests_failed"`
}

// Rules holds the thresholds. Defaults are conservative: unsure means no
// client alert.
type Rules struct {
	// MinSelfTests is the evidence needed before blaming anyone but the probe.
	MinSelfTests int
	// NetworkFailRatio is the share of failed self-tests that means the
	// network is at fault.
	NetworkFailRatio float64
	// MinNetworkFailures is the fewest failed self-tests that can blame the
	// network. One failure is too little either way: a single flaky
	// self-test must neither excuse a client nor blame it, so the run is
	// unknown instead.
	MinNetworkFailures int
}

// DefaultRules are used unless configured otherwise.
var DefaultRules = Rules{MinSelfTests: 2, NetworkFailRatio: 0.5, MinNetworkFailures: 2}

// Decision is a classification with the reason and the facts behind it.
type Decision struct {
	Class  Class  `json:"class"`
	Reason string `json:"reason"`
	Inputs Inputs `json:"inputs"`
}

// Decide applies the decision table.
func (r Rules) Decide(in Inputs) Decision {
	d := func(c Class, reason string) Decision { return Decision{Class: c, Reason: reason, Inputs: in} }

	switch {
	case in.Outcome == Delivered:
		return d(OK, "delivered on time")
	case !in.ProbeHealthy:
		return d(Probe, "receiving phone was not healthy during the test window")
	case in.Outcome == TriggerFailed:
		if in.SelfTest {
			return d(Probe, "our phone could not send the self-test")
		}
		if in.TriggerStatus != 0 {
			return d(Client, fmt.Sprintf("client endpoint returned HTTP %d", in.TriggerStatus))
		}
		if in.TriggerUnreachable {
			return d(Unknown, "client endpoint gave no answer; this can be our own network, so it is not counted against the client")
		}
		if in.TriggerBadConfig {
			return d(Client, "client endpoint address or settings are not valid")
		}
		return d(Unknown, "the test could not be started; this can be our own fault, so it is not counted against the client")
	case in.SelfTest:
		return d(Network, "our own self-test was "+string(in.Outcome))
	case in.SelfTestsTotal < r.MinSelfTests:
		return d(Unknown, fmt.Sprintf("only %d self-tests on this network in the window", in.SelfTestsTotal))
	case float64(in.SelfTestsFailed) >= r.NetworkFailRatio*float64(in.SelfTestsTotal) &&
		in.SelfTestsFailed < r.MinNetworkFailures:
		return d(Unknown, fmt.Sprintf("%d of %d self-tests on this network failed: too little to blame either side",
			in.SelfTestsFailed, in.SelfTestsTotal))
	case float64(in.SelfTestsFailed) >= r.NetworkFailRatio*float64(in.SelfTestsTotal):
		return d(Network, fmt.Sprintf("%d of %d self-tests on this network also failed", in.SelfTestsFailed, in.SelfTestsTotal))
	default:
		return d(Client, fmt.Sprintf("message %s while %d of %d self-tests on this network succeeded",
			in.Outcome, in.SelfTestsTotal-in.SelfTestsFailed, in.SelfTestsTotal))
	}
}
