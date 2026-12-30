package engine

import (
	"context"
	"errors"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Fresh self-tests --------------------------------------------------------
//
// Regular self-tests are hours apart, too far to say what the network was
// doing when a client's message went missing. So when a message is late, our
// phones text each other on that network right then, and the run is judged
// only once those results are in.

const (
	// lateSlack is how long after a plan's late limit we wait before asking,
	// for phones that received the SMS in time but upload it a little later.
	lateSlack = 30 * time.Second
	// selfTestSpacing keeps the fresh self-tests a little apart, so one
	// short hiccup does not fail them all.
	selfTestSpacing = 30 * time.Second
	// evidenceRecheck is how often a run waiting for self-tests is looked at.
	evidenceRecheck = 15 * time.Second
)

// evidenceAge is how old a self-test may be and still say something about a
// run. Once a problem is known, its incident is already open, so older ones
// will do and our phones send fewer messages.
func (e *Engine) evidenceAge(ctx context.Context, tx *store.SystemTx, planID, network string) (time.Duration, error) {
	known, err := tx.ProblemKnown(ctx, planID, network)
	if err != nil {
		return 0, err
	}
	if known {
		return e.Settings.KnownProblemEvery, nil
	}
	return e.Settings.EvidenceWindow, nil
}

// askSelfTests makes sure enough self-tests to a network were scheduled
// within the last age, queueing what is missing. It reports false when that
// is not possible: self-tests are off, or no two healthy SIMs are free.
func (e *Engine) askSelfTests(ctx context.Context, tx *store.SystemTx, network string, age time.Duration) (bool, error) {
	planID, clientID, err := tx.LockSelfTestPlan(ctx, network)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now := e.Now()
	have, _, err := tx.CountSelfTests(ctx, network, now.Add(-age))
	if err != nil {
		return false, err
	}
	healthySince := now.Add(-e.Settings.ProbeHealthyWithin)
	for at := now; have < e.Rules.MinSelfTests; have, at = have+1, at.Add(selfTestSpacing) {
		to, err := tx.PickSIM(ctx, store.SIMPick{Network: network, HealthySince: healthySince})
		if err != nil || to == "" {
			return false, err
		}
		from, err := tx.PickSIM(ctx, store.SIMPick{Network: network, HealthySince: healthySince,
			ExcludeSIM: to, PreferOther: true})
		if err != nil || from == "" {
			return false, err
		}
		if _, err := tx.QueueRun(ctx, store.NewRun{PlanID: planID, ClientID: clientID, Network: network,
			SIMID: to, FromSIMID: from, ScheduledAt: at}); err != nil {
			return false, err
		}
	}
	return true, nil
}

// askForLateRuns asks for self-tests for every client message that is late
// and still not here, while the problem is happening.
func (e *Engine) askForLateRuns(ctx context.Context, tx *store.SystemTx) error {
	late, err := tx.LateRunsWithoutSelfTests(ctx, e.Now(), lateSlack, e.Settings.Batch)
	if err != nil {
		return err
	}
	for _, l := range late {
		age, err := e.evidenceAge(ctx, tx, l.PlanID, l.Network)
		if err != nil {
			return err
		}
		if err := e.askForRun(ctx, tx, l.RunID, l.Network, age); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) askForRun(ctx context.Context, tx *store.SystemTx, runID, network string, age time.Duration) error {
	ok, err := e.askSelfTests(ctx, tx, network, age)
	if err != nil || !ok {
		return err
	}
	return tx.MarkSelfTestsAsked(ctx, runID, e.Now())
}

// evidence returns the self-tests that count for a failed client run which
// started at start and whose window closed at windowEnd. ready is false
// while results are still on their way.
func (e *Engine) evidence(ctx context.Context, tx *store.SystemTx, r store.FinishedRun, start, windowEnd time.Time) (total, failed int, ready bool, err error) {
	age, err := e.evidenceAge(ctx, tx, r.PlanID, r.Network)
	if err != nil {
		return 0, 0, false, err
	}
	now := e.Now()
	from, deadline := start.Add(-age), windowEnd.Add(e.Settings.ExpiryGrace+e.Settings.EvidenceWait)
	if now.Before(deadline) {
		if !r.SelfTestsAsked {
			if err := e.askForRun(ctx, tx, r.RunID, r.Network, age); err != nil {
				return 0, 0, false, err
			}
		}
		_, pending, err := tx.CountSelfTests(ctx, r.Network, from)
		if err != nil {
			return 0, 0, false, err
		}
		if pending > 0 {
			return 0, 0, false, tx.DeferClassification(ctx, r.RunID, now.Add(evidenceRecheck))
		}
		deadline = now
	}
	total, failed, err = tx.SelfTestStats(ctx, r.Network, from, deadline)
	return total, failed, true, err
}

// recheckNetworks keeps testing networks with an open incident, so we notice
// when they work again without waiting for the next regular self-test.
func (e *Engine) recheckNetworks(ctx context.Context, tx *store.SystemTx) error {
	networks, err := tx.NetworksWithIncident(ctx)
	if err != nil {
		return err
	}
	for _, n := range networks {
		if _, err := e.askSelfTests(ctx, tx, n, e.Settings.KnownProblemEvery); err != nil {
			return err
		}
	}
	return nil
}
