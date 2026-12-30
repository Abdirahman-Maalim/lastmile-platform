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
	"regexp"
	"strings"
	"sync"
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
	// Extra time after a window closes before a run counts as missing, for
	// phones that received the SMS in time but upload it a little later.
	ExpiryGrace time.Duration
	// After the server starts, wait this long before calling any run
	// missing: phones may still hold messages they received while it was
	// down. Zero (the default) turns the wait off.
	StartupGrace time.Duration
	// Client endpoints called at once.
	TriggerConcurrency int
	// How long before a run a self-test still counts as evidence, and how
	// long a finished run waits for the fresh ones we asked for.
	EvidenceWindow, EvidenceWait time.Duration
	// While an incident is open, how often its network is tested again (and
	// how old a self-test may then be).
	KnownProblemEvery time.Duration
	// Consecutive client-classified failures that open an incident, and
	// consecutive successes that close it.
	OpenAfter, CloseAfter int
	// A content alert opens when at least ContentAlertAfter messages within
	// ContentAlertWindow arrived with a changed sender ID or text on one plan
	// and network; that plan and network then stay quiet for
	// ContentAlertCooldown.
	ContentAlertAfter    int
	ContentAlertWindow   time.Duration
	ContentAlertCooldown time.Duration
	Batch                int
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
	set(&s.ExpiryGrace, DefaultExpiryGrace)
	if s.TriggerConcurrency <= 0 {
		s.TriggerConcurrency = 8
	}
	set(&s.EvidenceWindow, 5*time.Minute)
	set(&s.EvidenceWait, 12*time.Minute)
	set(&s.KnownProblemEvery, 20*time.Minute)
	if s.MaxTriggerTries <= 0 {
		s.MaxTriggerTries = 3
	}
	if s.OpenAfter <= 0 {
		s.OpenAfter = 3
	}
	if s.CloseAfter <= 0 {
		s.CloseAfter = 2
	}
	if s.ContentAlertAfter <= 0 {
		s.ContentAlertAfter = 3
	}
	set(&s.ContentAlertWindow, time.Hour)
	set(&s.ContentAlertCooldown, 6*time.Hour)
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

	startMu   sync.Mutex
	startedAt time.Time

	runs      *metrics.Counter
	noSIM     *metrics.Counter
	delay     *metrics.Histogram
	classes   *metrics.Counter
	content   *metrics.Counter
	alerts    *metrics.Counter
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
		alerts:    reg.NewCounter("lastmile_quality_alerts_total", "Quality alerts opened, by kind (false_delivery, content_changed).", "kind"),
		content:   reg.NewCounter("lastmile_content_checks_total", "Content checks on delivered client messages, by check (sender, text) and result (ok, changed).", "check", "result", "network"),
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

// noSIMRetry is roughly how soon a plan that found no free SIM tries again.
const noSIMRetry = 30 * time.Second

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
			queued, skipped := 0, 0
			for _, network := range p.Networks {
				// Client tests get a SIM to themselves; self-tests can share,
				// as they are matched on our own sender and a unique token.
				target, err := tx.PickSIM(ctx, store.SIMPick{Network: network, HealthySince: healthySince,
					Exclusive: p.Kind == "client"})
				if err != nil {
					return err
				}
				if target == "" {
					skipped++
					e.noSIM.Inc(network)
					continue
				}
				run := store.NewRun{PlanID: p.ID, ClientID: p.ClientID, Network: network, SIMID: target,
					ScheduledAt: now.Add(jitter(spread))}
				if p.TriggerKind == "probe_sms" {
					from, err := tx.PickSIM(ctx, store.SIMPick{Network: network, HealthySince: healthySince,
						ExcludeSIM: target, PreferOther: true})
					if err != nil {
						return err
					}
					if from == "" {
						skipped++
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
			// A plan that found its SIM busy must not wait a whole interval and
			// then meet the same rival at the same moment again, for ever.
			// With nothing queued it tries again shortly; with some networks
			// queued, its next round moves by a random amount instead, so
			// those networks are not tested too often.
			switch {
			case skipped > 0 && queued == 0:
				err = tx.SetNextRun(ctx, p.ID, now.Add(noSIMRetry+jitter(noSIMRetry)))
			case skipped > 0:
				err = tx.SetNextRun(ctx, p.ID, p.NextRunAt.Add(jitter(2*noSIMRetry)))
			}
			if err != nil {
				return err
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
	// Claim only what the pool can finish well inside the claim: two rounds
	// of calls, each at most callTimeout, so a run is never retried while
	// its first call is still going.
	limit := 2 * e.Settings.TriggerConcurrency
	var tasks []store.TriggerTask
	err := e.DB.System(ctx, func(tx *store.SystemTx) error {
		if _, err := tx.RecoverStuckRuns(ctx, e.Now(), e.Settings.MaxTriggerTries, e.Settings.ProbePickup); err != nil {
			return err
		}
		var err error
		tasks, err = tx.ClaimTriggerTasks(ctx, e.Now(), e.Settings.TriggerClaim, limit)
		return err
	})
	if err != nil {
		return err
	}
	work := make(chan store.TriggerTask)
	var wg sync.WaitGroup
	for i := 0; i < min(e.Settings.TriggerConcurrency, len(tasks)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range work {
				e.fire(ctx, t)
			}
		}()
	}
	for _, t := range tasks {
		work <- t
	}
	close(work)
	wg.Wait()
	return nil
}

// callTimeout bounds one call to a client endpoint.
const callTimeout = 20 * time.Second

func (e *Engine) fire(ctx context.Context, t store.TriggerTask) {
	// Results are recorded even during shutdown, so runs are not left
	// claimed. A run whose call was cut short by shutdown, or that hit an
	// internal error, is left for the recovery step instead of being blamed
	// on anyone.
	rec := context.WithoutCancel(ctx)
	record := func(fn func(tx *store.SystemTx) error) {
		err := e.DB.System(rec, fn)
		switch {
		case errors.Is(err, store.ErrNotFound):
			e.Log.WarnContext(rec, "trigger result arrived after the run was taken back; result dropped", "run", t.RunID)
		case err != nil:
			e.Log.ErrorContext(rec, "recording trigger result failed", "run", t.RunID, "err", err)
		}
	}
	if t.TriggerKind == "manual" {
		// Someone else sends the SMS; the window starts now.
		record(func(tx *store.SystemTx) error { return tx.MarkSent(rec, t.RunID, e.Now(), "", 0) })
		return
	}

	phone, err := e.Keys.Decrypt(t.TargetMSISDNEnc, store.PurposeMSISDN)
	if err != nil {
		e.Log.ErrorContext(ctx, "cannot decrypt test number", "run", t.RunID)
		return
	}
	var cfg trigger.HTTPConfig
	if err := json.Unmarshal(t.TriggerConfig, &cfg); err != nil {
		record(func(tx *store.SystemTx) error {
			return tx.MarkTriggerFailed(rec, t.RunID, store.TriggerErrConfig, 0, "trigger configuration is invalid")
		})
		return
	}
	var secret string
	if len(t.TriggerSecretEnc) > 0 {
		b, err := e.Keys.Decrypt(t.TriggerSecretEnc, store.PurposeTriggerSecret)
		if err != nil {
			e.Log.ErrorContext(ctx, "cannot decrypt trigger secret", "run", t.RunID)
			return
		}
		secret = string(b)
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	sentAt := e.Now()
	res, err := trigger.HTTP(callCtx, e.HTTP, e.Guard, cfg, secret, string(phone), t.RunID)
	switch {
	case err != nil && ctx.Err() != nil:
		return // shutting down; the recovery step retries this run
	case err != nil && (errors.Is(err, netguard.ErrBlockedAddress) || errors.Is(err, netguard.ErrBadURL)):
		record(func(tx *store.SystemTx) error {
			return tx.MarkTriggerFailed(rec, t.RunID, store.TriggerErrConfig, 0, "client endpoint address is not allowed")
		})
	case err != nil:
		record(func(tx *store.SystemTx) error {
			return tx.MarkTriggerFailed(rec, t.RunID, store.TriggerErrTransport, 0, "client endpoint gave no answer")
		})
	case !res.OK():
		record(func(tx *store.SystemTx) error {
			return tx.MarkTriggerFailed(rec, t.RunID, store.TriggerErrHTTP, res.Status,
				fmt.Sprintf("client endpoint returned HTTP %d", res.Status))
		})
	default:
		record(func(tx *store.SystemTx) error {
			return tx.MarkSent(rec, t.RunID, sentAt, res.GatewayMessageID, res.Status)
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
		fleet, err := tx.FleetNumberHashes(ctx)
		if err != nil {
			return err
		}
		for _, w := range waiting {
			if err := e.matchOne(ctx, tx, w, fleet); err != nil {
				return err
			}
		}
		if e.startingUp(now) {
			return nil
		}
		if _, err = tx.ExpireRuns(ctx, now, e.Settings.ExpiryGrace); err != nil {
			return err
		}
		return e.askForLateRuns(ctx, tx)
	})
}

// startingUp reports whether the server started less than StartupGrace ago,
// counted from the first Match.
func (e *Engine) startingUp(now time.Time) bool {
	e.startMu.Lock()
	defer e.startMu.Unlock()
	if e.startedAt.IsZero() {
		e.startedAt = now
	}
	return now.Sub(e.startedAt) < e.Settings.StartupGrace
}

func (e *Engine) matchOne(ctx context.Context, tx *store.SystemTx, w store.WaitingRun, fleet map[string]bool) error {
	from := w.SentAt.Add(-e.Settings.MatchSkew)
	to := w.SentAt.Add(time.Duration(w.TimeoutSeconds) * time.Second)
	cands, err := tx.LockCandidates(ctx, w.SIMID, from, to)
	if err != nil || len(cands) == 0 {
		return err
	}

	if w.Kind == "self" {
		// Our own self-test: from our sending SIM, carrying the run's token.
		raw, err := e.Keys.Decrypt(w.FromMSISDNEnc, store.PurposeMSISDN)
		if err != nil {
			// Only this run is affected: returning an error would undo and
			// stop the matching of every other run too.
			e.Log.ErrorContext(ctx, "cannot decrypt the sending SIM's number", "run", w.RunID)
			return nil
		}
		sender := sms.NormalizeSender(string(raw))
		token := SelfTestToken(w.RunID)
		for _, c := range cands {
			if c.Sender == sender && strings.Contains(c.Body, token) {
				return e.match(ctx, tx, w, c, store.ContentCheck{})
			}
		}
		return nil
	}

	re, err := sms.CompilePattern(w.CodePattern)
	if err != nil {
		e.Log.WarnContext(ctx, "invalid code pattern on plan; using the default", "run", w.RunID)
		re, _ = sms.CompilePattern("")
	}
	text := sms.CompileExpectedText(w.ExpectedText)
	ours := func(c store.Candidate) bool {
		// Never count an SMS from one of our own phones (a self-test) as a
		// client's message.
		return fleet[string(e.Keys.LookupHash(c.Sender))] || strings.HasPrefix(c.Body, selfTestPrefix)
	}

	// The client's message: from the expected sender, carrying a code.
	for _, c := range cands {
		if !ours(c) && sms.SenderMatches(w.SenderPattern, c.Sender) && sms.FindCode(re, c.Body) != "" {
			return e.match(ctx, tx, w, c, e.contentCheck(w, text, c, false))
		}
	}
	// Failing that, a message under another sender ID whose wording matches
	// the plan's expected text exactly: it arrived, but with its sender
	// changed on the way. Without an expected text there is nothing that
	// ties a message from an unknown sender to this client, so it is never
	// claimed.
	if text != nil && w.SenderPattern != "" {
		for _, c := range cands {
			if !ours(c) && sms.TextMatches(text, c.Body) {
				return e.match(ctx, tx, w, c, e.contentCheck(w, text, c, true))
			}
		}
	}
	return nil
}

// contentCheck compares what the phone showed with what the plan expects.
func (e *Engine) contentCheck(w store.WaitingRun, text *regexp.Regexp, c store.Candidate, senderChanged bool) store.ContentCheck {
	cc := store.ContentCheck{ReceivedSender: c.Sender}
	if w.SenderPattern != "" {
		cc.SenderChanged = &senderChanged
		e.content.Inc("sender", changedLabel(senderChanged), w.Network)
	}
	if text != nil {
		changed := !sms.TextMatches(text, c.Body)
		cc.TextChanged = &changed
		e.content.Inc("text", changedLabel(changed), w.Network)
	}
	return cc
}

func changedLabel(changed bool) string {
	if changed {
		return "changed"
	}
	return "ok"
}

// match records a run as delivered (or late) with its message.
func (e *Engine) match(ctx context.Context, tx *store.SystemTx, w store.WaitingRun, c store.Candidate, cc store.ContentCheck) error {
	delay := c.ReceivedAt.Sub(w.SentAt)
	if delay < 0 {
		delay = 0 // within clock skew
	}
	status := store.RunDelivered
	if delay > time.Duration(w.LateAfterSeconds)*time.Second {
		status = store.RunLate
	}
	if err := tx.MatchRun(ctx, w.RunID, c.MessageID, status, c.ReceivedAt, delay.Milliseconds(), cc); err != nil {
		return err
	}
	e.delay.Observe(delay.Seconds(), w.Network, w.Kind)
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

const selfTestPrefix = "lastmile check "

// SelfTestBody is the text of a self-test SMS.
func SelfTestBody(runID string) string {
	return selfTestPrefix + SelfTestToken(runID)
}

// Step 4 and 5: classify and incidents ---------------------------------------

// Classify judges finished runs and opens or closes incidents.
func (e *Engine) Classify(ctx context.Context) error {
	return e.DB.System(ctx, func(tx *store.SystemTx) error {
		runs, err := tx.LockUnclassifiedRuns(ctx, e.Now(), e.Settings.Batch)
		if err != nil {
			return err
		}
		for _, r := range runs {
			if err := e.classifyOne(ctx, tx, r); err != nil {
				return err
			}
		}
		n, err := tx.CloseStaleIncidents(ctx, e.Now())
		if err != nil {
			return err
		}
		if n > 0 {
			e.incidents.Add(float64(n), "any", "closed_stale")
		}
		if err := e.recheckNetworks(ctx, tx); err != nil {
			return err
		}
		return e.raiseQualityAlerts(ctx, tx)
	})
}

// raiseQualityAlerts opens alerts for false delivery receipts and for
// messages that keep arriving changed.
func (e *Engine) raiseQualityAlerts(ctx context.Context, tx *store.SystemTx) error {
	now := e.Now()
	n, err := tx.RaiseFalseDeliveryAlerts(ctx, now)
	if err != nil {
		return err
	}
	if n > 0 {
		e.alerts.Add(float64(n), store.AlertFalseDelivery)
	}
	n, err = tx.RaiseContentAlerts(ctx, now, e.Settings.ContentAlertWindow, e.Settings.ContentAlertAfter, e.Settings.ContentAlertCooldown)
	if err != nil {
		return err
	}
	if n > 0 {
		e.alerts.Add(float64(n), store.AlertContentChanged)
	}
	return nil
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
	// A phone is healthy if it is active and was heard from near the end of
	// the run's window (or later). For a self-test both phones must be.
	seenSince := windowEnd.Add(-e.Settings.ProbeHealthyWithin)
	healthy := r.ProbeActive && r.ProbeLastSeenAt != nil && !r.ProbeLastSeenAt.Before(seenSince)
	if r.HasFromProbe {
		healthy = healthy && r.FromProbeActive && r.FromProbeLastSeenAt != nil && !r.FromProbeLastSeenAt.Before(seenSince)
	}

	in := classify.Inputs{
		Outcome:            outcomeOf(r.Status),
		SelfTest:           r.Kind == "self",
		ProbeHealthy:       healthy,
		TriggerStatus:      r.TriggerStatus,
		TriggerUnreachable: r.TriggerErrorKind == store.TriggerErrTransport,
		TriggerBadConfig:   r.TriggerErrorKind == store.TriggerErrConfig,
	}
	if !in.SelfTest && healthy && in.Outcome != classify.Delivered && in.Outcome != classify.TriggerFailed {
		total, failed, ready, err := e.evidence(ctx, tx, r, start, windowEnd)
		if err != nil || !ready {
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

// DefaultExpiryGrace is how long after its timeout a run waits for a late
// upload from the phone before it is closed. A SIM runs one client test at
// a time, so a plan cannot test more often than timeout plus this grace.
const DefaultExpiryGrace = 2 * time.Minute

// updateClientIncident opens an incident after OpenAfter client failures in
// a row on a plan and network, and closes it after CloseAfter successes.
// recentSince is how far back results may count towards an incident:
// about the time n+1 runs of the plan take. A run cannot start more often
// than the plan's interval, nor (since a client test has its SIM to itself)
// before the previous run's window and grace have passed, so the spacing
// per run is the longer of the two, plus a minute of slack. A run can also
// wait EvidenceWait before it is judged.
func (e *Engine) recentSince(r store.FinishedRun, n int) time.Time {
	perRun := max(time.Duration(r.IntervalSeconds)*time.Second,
		time.Duration(r.TimeoutSeconds)*time.Second+e.Settings.ExpiryGrace) + time.Minute
	return e.Now().Add(-time.Duration(n+1)*perRun - e.Settings.EvidenceWait)
}

func (e *Engine) updateClientIncident(ctx context.Context, tx *store.SystemTx, r store.FinishedRun, d classify.Decision) error {
	n := max(e.Settings.OpenAfter, e.Settings.CloseAfter)
	recent, err := tx.RecentClasses(ctx, r.PlanID, r.Network, n, e.recentSince(r, n))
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
	recent, err := tx.RecentClasses(ctx, r.PlanID, r.Network, n, e.recentSince(r, n))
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
		e.probeSeen.Replace(func(set func(float64, ...string)) {
			for _, p := range probes {
				if p.LastSeenAt != nil {
					set(now.Sub(*p.LastSeenAt).Seconds(), p.Name)
				}
			}
		})
		e.probeBatt.Replace(func(set func(float64, ...string)) {
			for _, p := range probes {
				if p.BatteryPct != nil {
					set(float64(*p.BatteryPct), p.Name)
				}
			}
		})
		e.probeSig.Replace(func(set func(float64, ...string)) {
			for _, p := range probes {
				if p.SignalDBM != nil {
					set(float64(*p.SignalDBM), p.Name)
				}
			}
		})
		up := 0
		for _, p := range probes {
			fresh := p.LastSeenAt != nil && now.Sub(*p.LastSeenAt) <= e.Settings.ProbeHealthyWithin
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
				fmt.Sprintf("probe %s has not sent a heartbeat since %s", p.Name, p.LastSeenAt.UTC().Format("Monday 2 January 2006, 15:04 UTC")), now)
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
