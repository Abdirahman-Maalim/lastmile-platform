// Package engine runs tests from start to finish:
//
//  1. Schedule: due plans become queued runs, one per network, each on a
//     healthy SIM, staggered so they do not all fire at once.
//  2. Trigger: queued runs are started by calling the client's endpoint (or,
//     for self-tests, by one of our phones, which collects them itself).
//  3. Match: each sent run is paired with the SMS that arrived, or marked
//     missing when its window closes. Matched message bodies are deleted.
//  4. Classify: each finished run is judged ok, client, network, probe or
//     unknown, using the classify decision table, and the inputs are stored.
//  5. Incidents: sustained failures open incidents; recoveries close them.
//     Probes that stop sending heartbeats open probe incidents.
//
// Every step is a short database transaction using SKIP LOCKED, so steps
// can run often and in parallel without doing the same work twice.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/classify"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/sms"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/trigger"
)

// Settings tune the engine. Defaults are applied by New.
type Settings struct {
	// A probe that has not sent a heartbeat for this long is unhealthy: no
	// runs are scheduled on it and its results are not trusted.
	ProbeHealthyWithin time.Duration
	// How long a trigger call may hold a run before it is retried.
	TriggerClaim    time.Duration
	MaxTriggerTries int
	// How long a phone has to pick up and confirm a self-test.
	ProbePickup time.Duration
	// Allowed difference between our clocks when matching (a message may
	// appear to arrive slightly before it was sent).
	MatchSkew time.Duration
	// Window before a run in which self-tests count as evidence.
	EvidenceWindow time.Duration
	// Consecutive client-classified failures that open an incident, and
	// consecutive successes that close it.
	OpenAfter, CloseAfter int
	Batch                 int
}

func (s *Settings) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&s.ProbeHealthyWithin, 2*time.Minute)
	set(&s.TriggerClaim, time.Minute)
	set(&s.ProbePickup, 2*time.Minute)
	set(&s.MatchSkew, 5*time.Second)
	set(&s.EvidenceWindow, 15*time.Minute)
	if s.MaxTriggerTries <= 0 {
		s.MaxTriggerTries = 3
	}
	if s.OpenAfter <= 0 {
		s.OpenAfter = 3
	}
	if s.CloseAfter <= 0 {
		s.CloseAfter = 2
	}
	if s.Batch <= 0 {
		s.Batch = 100
	}
}

// Engine runs the steps. Each exported method is one worker step.
type Engine struct {
	DB       *store.DB
	Keys     *secure.Keys
	Log      *slog.Logger
	HTTP     *http.Client
	Guard    netguard.Options
	Rules    classify.Rules
	Terms    string
	Settings Settings
	Now      func() time.Time

	runs      *metrics.Counter
	noSIM     *metrics.Counter
	delay     *metrics.Histogram
	classes   *metrics.Counter
	incidents *metrics.Counter
	probesUp  *metrics.Gauge
	probeBatt *metrics.Gauge
	probeSig  *metrics.Gauge
	probeSeen *metrics.Gauge
}

// New builds an engine and registers its metrics.
func New(db *store.DB, keys *secure.Keys, log *slog.Logger, reg *metrics.Registry, guard netguard.Options, termsVersion string, s Settings) *Engine {
	s.defaults()
	return &Engine{
		DB:       db,
		Keys:     keys,
		Log:      log,
		HTTP:     netguard.NewClient(guard),
		Guard:    guard,
		Rules:    classify.DefaultRules,
		Terms:    termsVersion,
		Settings: s,
		Now:      time.Now,

		runs:      reg.NewCounter("lastmile_test_runs_total", "Test runs by final status and network.", "status", "network", "kind"),
		noSIM:     reg.NewCounter("lastmile_schedule_no_sim_total", "Runs not scheduled because no healthy SIM was available.", "network"),
		delay:     reg.NewHistogram("lastmile_delivery_delay_seconds", "Delivery delay of matched test messages.", []float64{1, 2, 5, 10, 20, 30, 60, 120, 300}, "network", "kind"),
		classes:   reg.NewCounter("lastmile_classifications_total", "Classified runs by class.", "class", "kind"),
		incidents: reg.NewCounter("lastmile_incidents_total", "Incidents opened and closed.", "scope", "event"),
		probesUp:  reg.NewGauge("lastmile_probes_healthy", "Active probes with a recent heartbeat."),
		probeBatt: reg.NewGauge("lastmile_probe_battery_percent", "Latest battery level per probe.", "probe"),
		probeSig:  reg.NewGauge("lastmile_probe_signal_dbm", "Latest signal strength per probe.", "probe"),
		probeSeen: reg.NewGauge("lastmile_probe_last_heartbeat_seconds", "Seconds since each probe's last heartbeat.", "probe"),
	}
}

// jitter returns a random duration in [0, max).
func jitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

// Step 1: schedule -----------------------------------------------------------

// Schedule queues runs for every due plan.
func (e *Engine) Schedule(ctx context.Context) error {
	now := e.Now()
	return e.DB.System(ctx, func(tx *store.SystemTx) error {
		plans, err := tx.ClaimDuePlans(ctx, now, e.Terms, e.Settings.Batch)
		if err != nil {
			return err
		}
		healthySince := now.Add(-e.Settings.ProbeHealthyWithin)
		for _, p := range plans {
			// Spread runs over the first quarter of the interval (at most 30s).
			spread := min(time.Duration(p.IntervalSeconds)*time.Second/4, 30*time.Second)
			queued := 0
			for _, network := range p.Networks {
				target, err := tx.PickSIM(ctx, network, healthySince, "", false)
				if err != nil {
					return err
				}
				if target == "" {
					e.noSIM.Inc(network)
					continue
				}
				run := store.NewRun{PlanID: p.ID, ClientID: p.ClientID, Network: network, SIMID: target,
					ScheduledAt: now.Add(jitter(spread))}
				if p.TriggerKind == "probe_sms" {
					from, err := tx.PickSIM(ctx, network, healthySince, target, true)
					if err != nil {
						return err
					}
					if from == "" {
						e.noSIM.Inc(network)
						continue
					}
					run.FromSIMID = from
				}
				if _, err := tx.QueueRun(ctx, run); err != nil {
					return err
				}
				queued++
			}
			if queued > 0 && !p.Internal {
				if err := tx.AddUsage(ctx, p.ClientID, now, "test_runs", queued); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Step 2: trigger ------------------------------------------------------------

// Trigger starts queued runs. Client endpoints are called outside any
// database transaction, so a slow endpoint never holds locks.
func (e *Engine) Trigger(ctx context.Context) error {
	var tasks []store.TriggerTask
	err := e.DB.System(ctx, func(tx *store.SystemTx) error {
		if _, err := tx.RecoverStuckRuns(ctx, e.Now(), e.Settings.MaxTriggerTries, e.Settings.ProbePickup); err != nil {
			return err
		}
		var err error
		tasks, err = tx.ClaimTriggerTasks(ctx, e.Now(), e.Settings.TriggerClaim, e.Settings.Batch)
		return err
	})
	if err != nil {
		return err
	}
	for _, t := range tasks {
		e.fire(ctx, t)
	}
	return nil
}

func (e *Engine) fire(ctx context.Context, t store.TriggerTask) {
	record := func(fn func(tx *store.SystemTx) error) {
		if err := e.DB.System(ctx, fn); err != nil && !errors.Is(err, store.ErrNotFound) {
			e.Log.ErrorContext(ctx, "recording trigger result failed", "run", t.RunID, "err", err)
		}
	}
	if t.TriggerKind == "manual" {
		// Someone else sends the SMS; the window starts now.
		record(func(tx *store.SystemTx) error { return tx.MarkSent(ctx, t.RunID, e.Now(), "", 0) })
		return
	}

	phone, err := e.Keys.Decrypt(t.TargetMSISDNEnc, store.PurposeMSISDN)
	if err != nil {
		record(func(tx *store.SystemTx) error {
			return tx.MarkTriggerFailed(ctx, t.RunID, 0, "internal: cannot read test number")
		})
		return
	}
	var cfg trigger.HTTPConfig
	if err := json.Unmarshal(t.TriggerConfig, &cfg); err != nil {
		record(func(tx *store.SystemTx) error {
			return tx.MarkTriggerFailed(ctx, t.RunID, 0, "trigger configuration is invalid")
		})
		return
	}
	var secret string
	if len(t.TriggerSecretEnc) > 0 {
		b, err := e.Keys.Decrypt(t.TriggerSecretEnc, store.PurposeTriggerSecret)
		if err != nil {
			record(func(tx *store.SystemTx) error {
				return tx.MarkTriggerFailed(ctx, t.RunID, 0, "internal: cannot read trigger secret")
			})
			return
		}
		secret = string(b)
	}

	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	sentAt := e.Now()
	res, err := trigger.HTTP(callCtx, e.HTTP, e.Guard, cfg, secret, string(phone), t.RunID)
	switch {
	case err != nil:
		msg := "could not reach the client endpoint"
		if errors.Is(err, netguard.ErrBlockedAddress) || errors.Is(err, netguard.ErrBadURL) {
			msg = "client endpoint address is not allowed"
		}
		record(func(tx *store.SystemTx) error { return tx.MarkTriggerFailed(ctx, t.RunID, 0, msg) })
	case !res.OK():
		record(func(tx *store.SystemTx) error {
			return tx.MarkTriggerFailed(ctx, t.RunID, res.Status, fmt.Sprintf("client endpoint returned HTTP %d", res.Status))
		})
	default:
		record(func(tx *store.SystemTx) error {
			return tx.MarkSent(ctx, t.RunID, sentAt, res.GatewayMessageID, res.Status)
		})
	}
}

// Step 3: match --------------------------------------------------------------

// Match pairs sent runs with arrived messages and expires runs whose window
// has closed.
func (e *Engine) Match(ctx context.Context) error {
	now := e.Now()
	return e.DB.System(ctx, func(tx *store.SystemTx) error {
		waiting, err := tx.LockWaitingRuns(ctx, e.Settings.Batch)
		if err != nil {
			return err
		}
		for _, w := range waiting {
			if err := e.matchOne(ctx, tx, w); err != nil {
				return err
			}
		}
		_, err = tx.ExpireRuns(ctx, now)
		return err
	})
}

func (e *Engine) matchOne(ctx context.Context, tx *store.SystemTx, w store.WaitingRun) error {
	from := w.SentAt.Add(-e.Settings.MatchSkew)
	to := w.SentAt.Add(time.Duration(w.TimeoutSeconds) * time.Second)
	cands, err := tx.LockCandidates(ctx, w.SIMID, from, to)
	if err != nil || len(cands) == 0 {
		return err
	}

	var accept func(c store.Candidate) bool
	if w.Kind == "self" {
		// Our own self-test: from our sending SIM, carrying the run's token.
		raw, err := e.Keys.Decrypt(w.FromMSISDNEnc, store.PurposeMSISDN)
		if err != nil {
			return fmt.Errorf("decrypt sending SIM: %w", err)
		}
		sender := sms.NormalizeSender(string(raw))
		token := SelfTestToken(w.RunID)
		accept = func(c store.Candidate) bool { return c.Sender == sender && strings.Contains(c.Body, token) }
	} else {
		re, err := sms.CompilePattern(w.CodePattern)
		if err != nil {
			e.Log.WarnContext(ctx, "invalid code pattern on plan; using the default", "run", w.RunID)
			re, _ = sms.CompilePattern("")
		}
		accept = func(c store.Candidate) bool {
			return sms.SenderMatches(w.SenderPattern, c.Sender) && sms.FindCode(re, c.Body) != ""
		}
	}

	for _, c := range cands {
		if !accept(c) {
			continue
		}
		delay := c.ReceivedAt.Sub(w.SentAt)
		if delay < 0 {
			delay = 0 // within clock skew
		}
		status := store.RunDelivered
		if delay > time.Duration(w.LateAfterSeconds)*time.Second {
			status = store.RunLate
		}
		if err := tx.MatchRun(ctx, w.RunID, c.MessageID, status, c.ReceivedAt, delay.Milliseconds()); err != nil {
			return err
		}
		e.delay.Observe(delay.Seconds(), w.Network, w.Kind)
		return nil
	}
	return nil
}

// SelfTestToken is the short code our phones put in a self-test SMS, so the
// receiving side can tell which run it belongs to.
func SelfTestToken(runID string) string {
	if len(runID) < 8 {
		return runID
	}
	return "LM" + runID[:8]
}

// SelfTestBody is the text of a self-test SMS.
func SelfTestBody(runID string) string {
	return "lastmile check " + SelfTestToken(runID)
}

// Step 4 and 5: classify and incidents ---------------------------------------

// Classify judges finished runs and opens or closes incidents.
func (e *Engine) Classify(ctx context.Context) error {
	return e.DB.System(ctx, func(tx *store.SystemTx) error {
		runs, err := tx.LockUnclassifiedRuns(ctx, e.Settings.Batch)
		if err != nil {
			return err
		}
		for _, r := range runs {
			if err := e.classifyOne(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	})
}

func outcomeOf(status string) classify.Outcome {
	switch status {
	case store.RunDelivered:
		return classify.Delivered
	case store.RunLate:
		return classify.Late
	case store.RunMissing:
		return classify.Missing
	default:
		return classify.TriggerFailed
	}
}

func (e *Engine) classifyOne(ctx context.Context, tx *store.SystemTx, r store.FinishedRun) error {
	start := r.ScheduledAt
	if r.SentAt != nil {
		start = *r.SentAt
	}
	windowEnd := start.Add(time.Duration(r.TimeoutSeconds) * time.Second)
	if r.Status == store.RunFailed {
		windowEnd = start
	}
	// The receiving phone is healthy if it is active and was heard from
	// near the end of the run's window (or later).
	healthy := r.ProbeActive && r.ProbeLastSeenAt != nil &&
		!r.ProbeLastSeenAt.Before(windowEnd.Add(-e.Settings.ProbeHealthyWithin))

	in := classify.Inputs{
		Outcome:       outcomeOf(r.Status),
		SelfTest:      r.Kind == "self",
		ProbeHealthy:  healthy,
		TriggerStatus: r.TriggerStatus,
	}
	if !in.SelfTest && in.Outcome != classify.Delivered && in.Outcome != classify.TriggerFailed {
		total, failed, err := tx.SelfTestStats(ctx, r.Network, start.Add(-e.Settings.EvidenceWindow), windowEnd)
		if err != nil {
			return err
		}
		in.SelfTestsTotal, in.SelfTestsFailed = total, failed
	}
	d := e.Rules.Decide(in)
	if err := tx.SetClassification(ctx, r.RunID, string(d.Class), d); err != nil {
		return err
	}
	kind := r.Kind
	e.classes.Inc(string(d.Class), kind)
	e.runs.Inc(r.Status, r.Network, kind)

	switch {
	case r.Kind == "self":
		return e.updateNetworkIncident(ctx, tx, r, d)
	case d.Class == classify.OK || d.Class == classify.Client || d.Class == classify.Network:
		return e.updateClientIncident(ctx, tx, r, d)
	}
	return nil
}

func allEqual(xs []string, v string, n int) bool {
	if len(xs) < n {
		return false
	}
	for _, x := range xs[:n] {
		if x != v {
			return false
		}
	}
	return true
}

// updateClientIncident opens an incident after OpenAfter client failures in
// a row on a plan and network, and closes it after CloseAfter successes.
func (e *Engine) updateClientIncident(ctx context.Context, tx *store.SystemTx, r store.FinishedRun, d classify.Decision) error {
	n := max(e.Settings.OpenAfter, e.Settings.CloseAfter)
	recent, err := tx.RecentClasses(ctx, r.PlanID, r.Network, n)
	if err != nil {
		return err
	}
	now := e.Now()
	if allEqual(recent, string(classify.Client), e.Settings.OpenAfter) {
		opened, err := tx.OpenClientIncident(ctx, r.ClientID, r.PlanID, r.Network,
			fmt.Sprintf("%d tests in a row failed on %s: %s", e.Settings.OpenAfter, r.Network, d.Reason), d, now)
		if err != nil {
			return err
		}
		if opened {
			e.incidents.Inc("client", "opened")
		}
		return nil
	}
	if allEqual(recent, string(classify.OK), e.Settings.CloseAfter) {
		closed, err := tx.CloseClientIncident(ctx, r.PlanID, r.Network, now)
		if err != nil {
			return err
		}
		if closed {
			e.incidents.Inc("client", "closed")
		}
	}
	return nil
}

// updateNetworkIncident does the same for our own self-tests per network.
func (e *Engine) updateNetworkIncident(ctx context.Context, tx *store.SystemTx, r store.FinishedRun, d classify.Decision) error {
	n := max(e.Settings.OpenAfter, e.Settings.CloseAfter)
	recent, err := tx.RecentClasses(ctx, r.PlanID, r.Network, n)
	if err != nil {
		return err
	}
	now := e.Now()
	if allEqual(recent, string(classify.Network), e.Settings.OpenAfter) {
		opened, err := tx.OpenNetworkIncident(ctx, r.Network,
			fmt.Sprintf("%d self-tests in a row failed on %s", e.Settings.OpenAfter, r.Network), d, now)
		if err != nil {
			return err
		}
		if opened {
			e.incidents.Inc("network", "opened")
		}
		return nil
	}
	if allEqual(recent, string(classify.OK), e.Settings.CloseAfter) {
		closed, err := tx.CloseNetworkIncident(ctx, r.Network, now)
		if err != nil {
			return err
		}
		if closed {
			e.incidents.Inc("network", "closed")
		}
	}
	return nil
}

// Probe health ---------------------------------------------------------------

// ProbeHealth opens incidents for probes that stopped sending heartbeats,
// closes them when they return, and updates the probe metrics.
func (e *Engine) ProbeHealth(ctx context.Context) error {
	now := e.Now()
	return e.DB.System(ctx, func(tx *store.SystemTx) error {
		probes, err := tx.ActiveProbeHealth(ctx)
		if err != nil {
			return err
		}
		e.probeBatt.Reset()
		e.probeSig.Reset()
		e.probeSeen.Reset()
		up := 0
		for _, p := range probes {
			fresh := p.LastSeenAt != nil && now.Sub(*p.LastSeenAt) <= e.Settings.ProbeHealthyWithin
			if p.LastSeenAt != nil {
				e.probeSeen.Set(now.Sub(*p.LastSeenAt).Seconds(), p.Name)
			}
			if p.BatteryPct != nil {
				e.probeBatt.Set(float64(*p.BatteryPct), p.Name)
			}
			if p.SignalDBM != nil {
				e.probeSig.Set(float64(*p.SignalDBM), p.Name)
			}
			if fresh {
				up++
				closed, err := tx.CloseProbeIncident(ctx, p.ProbeID, now)
				if err != nil {
					return err
				}
				if closed {
					e.incidents.Inc("probe", "closed")
				}
				continue
			}
			// A probe that has never reported is not "down", just not set up.
			if p.LastSeenAt == nil {
				continue
			}
			opened, err := tx.OpenProbeIncident(ctx, p.ProbeID,
				fmt.Sprintf("probe %s has not sent a heartbeat since %s", p.Name, p.LastSeenAt.UTC().Format(time.RFC3339)), now)
			if err != nil {
				return err
			}
			if opened {
				e.incidents.Inc("probe", "opened")
			}
		}
		e.probesUp.Set(float64(up))
		return nil
	})
}
