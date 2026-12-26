// Package notify tells people about incidents and forwards SMS on lent
// numbers. Everything goes through outboxes in the database (webhook
// deliveries and emails), so nothing is lost if the server restarts, and
// each message is sent once even if queued twice.
package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Mailer sends one plain-text email.
type Mailer interface {
	Send(ctx context.Context, to, subject, body string) error
}

// Retry policy for webhooks and emails: 30 s, 1 min, 2 min, ... capped at
// an hour, giving up after MaxAttempts (about 3 hours in all).
const MaxAttempts = 10

func backoff(attempt int) time.Duration {
	d := 30 * time.Second
	for i := 1; i < attempt && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}

// Notifier announces incidents and delivers the outboxes.
type Notifier struct {
	DB         *store.DB
	Keys       *secure.Keys
	Log        *slog.Logger
	HTTP       *http.Client
	Guard      netguard.Options
	Mail       Mailer // nil when email is not configured
	OwnerEmail string // receives network and probe incidents
	Now        func() time.Time

	webhooks *metrics.Counter
	emails   *metrics.Counter
	forwards *metrics.Counter
}

// New builds a notifier and registers its metrics.
func New(db *store.DB, keys *secure.Keys, log *slog.Logger, reg *metrics.Registry, guard netguard.Options, mail Mailer, ownerEmail string) *Notifier {
	return &Notifier{
		DB: db, Keys: keys, Log: log, Guard: guard, Mail: mail, OwnerEmail: ownerEmail, Now: time.Now,
		HTTP:     netguard.NewClient(netguard.Options{AllowPrivate: guard.AllowPrivate, Timeout: 10 * time.Second}),
		webhooks: reg.NewCounter("lastmile_webhook_deliveries_total", "Webhook delivery attempts by event and result.", "event", "result"),
		emails:   reg.NewCounter("lastmile_emails_total", "Email send attempts by result.", "result"),
		forwards: reg.NewCounter("lastmile_hosted_sms_total", "SMS on lent numbers queued for forwarding."),
	}
}

// Announcing incidents ----------------------------------------------------------

// IncidentPayload is the webhook body for incident events.
type IncidentPayload struct {
	Event    string       `json:"event"`
	Incident IncidentInfo `json:"incident"`
}

// IncidentInfo describes an incident to a client.
type IncidentInfo struct {
	ID        string     `json:"id"`
	PlanID    string     `json:"plan_id,omitempty"`
	PlanName  string     `json:"plan_name,omitempty"`
	Network   string     `json:"network,omitempty"`
	Cause     string     `json:"cause"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

// Announce queues a webhook and an email for every incident that opened or
// closed since the last run. Client incidents go to that client; network
// and probe incidents go to the owner.
func (n *Notifier) Announce(ctx context.Context) error {
	now := n.Now()
	return n.DB.System(ctx, func(tx *store.SystemTx) error {
		notices, err := tx.LockIncidentNotices(ctx, 100)
		if err != nil {
			return err
		}
		for _, in := range notices {
			// Each incident under its own savepoint: one that cannot be
			// queued is logged and retried, and never blocks the others.
			if err := tx.Savepoint(ctx); err != nil {
				return err
			}
			if err := n.announceOne(ctx, tx, in, now); err != nil {
				n.Log.ErrorContext(ctx, "announcing incident failed", "incident", in.ID, "err", err)
				if err := tx.RollbackTo(ctx); err != nil {
					return err
				}
				continue
			}
			if err := tx.ReleaseSavepoint(ctx); err != nil {
				return err
			}
		}
		return n.announceAlerts(ctx, tx, now)
	})
}

// AlertPayload is the webhook body for quality alert events.
type AlertPayload struct {
	Event string    `json:"event"`
	Alert AlertInfo `json:"alert"`
}

// AlertInfo describes a quality alert to a client.
type AlertInfo struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	PlanID        string    `json:"plan_id"`
	PlanName      string    `json:"plan_name"`
	Network       string    `json:"network"`
	Runs          int       `json:"runs"`
	SenderChanged int       `json:"sender_changed,omitempty"`
	TextChanged   int       `json:"text_changed,omitempty"`
	FirstAt       time.Time `json:"first_at"`
	LastAt        time.Time `json:"last_at"`
}

// announceAlerts queues a webhook and an email for each new quality alert.
func (n *Notifier) announceAlerts(ctx context.Context, tx *store.SystemTx, now time.Time) error {
	notices, err := tx.LockAlertNotices(ctx, 100)
	if err != nil {
		return err
	}
	for _, a := range notices {
		if err := tx.Savepoint(ctx); err != nil {
			return err
		}
		if err := n.announceAlert(ctx, tx, a, now); err != nil {
			n.Log.ErrorContext(ctx, "announcing quality alert failed", "alert", a.ID, "err", err)
			if err := tx.RollbackTo(ctx); err != nil {
				return err
			}
			continue
		}
		if err := tx.ReleaseSavepoint(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (n *Notifier) announceAlert(ctx context.Context, tx *store.SystemTx, a store.AlertNotice, now time.Time) error {
	event := "alert." + a.Kind
	if a.WebhookURL != "" {
		info := AlertInfo{ID: a.ID, Kind: a.Kind, PlanID: a.PlanID, PlanName: a.PlanName, Network: a.Network,
			Runs: a.Runs, SenderChanged: a.SenderChanged, TextChanged: a.TextChanged, FirstAt: a.FirstAt, LastAt: a.LastAt}
		if err := tx.QueueWebhook(ctx, a.ClientID, "", event, "alert:"+a.ID+":webhook",
			AlertPayload{Event: event, Alert: info}, now); err != nil {
			return err
		}
	}
	if a.AlertEmail != "" && n.Mail != nil {
		subject, body := alertEmail(a)
		if err := tx.QueueEmail(ctx, a.ClientID, "alert:"+a.ID+":email", a.AlertEmail, subject, body, now); err != nil {
			return err
		}
	}
	return tx.MarkAlertNotified(ctx, a.ID, now)
}

func alertEmail(a store.AlertNotice) (string, string) {
	what := fmt.Sprintf("%s on %s", a.PlanName, a.Network)
	var b strings.Builder
	var title string
	switch a.Kind {
	case store.AlertFalseDelivery:
		title = "Delivery receipts that did not match"
		fmt.Fprintf(&b, "Your SMS provider reported %d test message(s) for %s as delivered, but they never reached our phone.\n\n", a.Runs, what)
		b.WriteString("A supplier on this route may be sending delivery receipts for messages it did not deliver. Your customers may not be receiving their codes.\n\n")
	default:
		title = "Messages arriving changed"
		fmt.Fprintf(&b, "%d test message(s) for %s arrived changed on the way.\n", a.Runs, what)
		fmt.Fprintf(&b, "Sender ID changed: %d. Text changed: %d.\n\n", a.SenderChanged, a.TextChanged)
		b.WriteString("This often means a supplier switched your messages to another route. A changed sender ID can make your messages look like a scam to customers.\n\n")
	}
	fmt.Fprintf(&b, "First: %s\n", a.FirstAt.UTC().Format(time.RFC1123))
	fmt.Fprintf(&b, "Last: %s\n", a.LastAt.UTC().Format(time.RFC1123))
	fmt.Fprintf(&b, "Alert ID: %s\n", a.ID)
	b.WriteString("\nThis message was sent automatically by lastmile.\n")
	return truncateRunes(fmt.Sprintf("[lastmile] %s: %s", title, what), 200), truncateRunes(b.String(), 20000)
}

func (n *Notifier) announceOne(ctx context.Context, tx *store.SystemTx, in store.IncidentNotice, now time.Time) error {
	info := IncidentInfo{ID: in.ID, PlanID: in.PlanID, PlanName: in.PlanName, Network: in.Network,
		Cause: in.Cause, StartedAt: in.StartedAt, EndedAt: in.EndedAt}
	subject, body := incidentEmail(in, info)

	if in.Scope == "client" {
		if in.WebhookURL != "" {
			key := "incident:" + in.ID + ":" + in.Event + ":webhook"
			if err := tx.QueueWebhook(ctx, in.ClientID, "", in.Event, key,
				IncidentPayload{Event: in.Event, Incident: info}, now); err != nil {
				return err
			}
		}
		if in.AlertEmail != "" && n.Mail != nil {
			key := "incident:" + in.ID + ":" + in.Event + ":email"
			if err := tx.QueueEmail(ctx, in.ClientID, key, in.AlertEmail, subject, body, now); err != nil {
				return err
			}
		}
	} else if n.OwnerEmail != "" && n.Mail != nil {
		key := "incident:" + in.ID + ":" + in.Event + ":owner"
		if err := tx.QueueEmail(ctx, "", key, n.OwnerEmail, subject, body, now); err != nil {
			return err
		}
	}
	return tx.MarkIncidentNotified(ctx, in.ID, in.Event, now)
}

func incidentEmail(in store.IncidentNotice, info IncidentInfo) (string, string) {
	what := in.Network
	switch in.Scope {
	case "client":
		what = fmt.Sprintf("%s on %s", in.PlanName, in.Network)
	case "probe":
		what = "a probe phone"
	}
	var b strings.Builder
	if in.Event == "incident.opened" {
		fmt.Fprintf(&b, "lastmile detected a problem with %s.\n\n", what)
	} else {
		fmt.Fprintf(&b, "The problem with %s has ended.\n\n", what)
	}
	fmt.Fprintf(&b, "Cause: %s\n", info.Cause)
	fmt.Fprintf(&b, "Started: %s\n", info.StartedAt.UTC().Format(time.RFC1123))
	if info.EndedAt != nil {
		fmt.Fprintf(&b, "Ended: %s\n", info.EndedAt.UTC().Format(time.RFC1123))
	}
	fmt.Fprintf(&b, "Incident ID: %s\n", info.ID)
	b.WriteString("\nThis message was sent automatically by lastmile.\n")
	state := "Problem"
	if in.Event == "incident.closed" {
		state = "Resolved"
	}
	return truncateRunes(fmt.Sprintf("[lastmile] %s: %s", state, what), 200), truncateRunes(b.String(), 20000)
}

// truncateRunes shortens s to at most n characters, as the outbox stores it.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// Delivering webhooks -----------------------------------------------------------

// DeliverWebhooks sends due webhooks, a few at a time.
func (n *Notifier) DeliverWebhooks(ctx context.Context) error {
	var jobs []store.WebhookJob
	err := n.DB.System(ctx, func(tx *store.SystemTx) error {
		var err error
		jobs, err = tx.ClaimWebhooks(ctx, n.Now(), time.Minute, 16)
		return err
	})
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j store.WebhookJob) {
			defer wg.Done()
			defer func() { <-sem }()
			n.deliverOne(ctx, j)
		}(j)
	}
	wg.Wait()
	return nil
}

func (n *Notifier) deliverOne(ctx context.Context, j store.WebhookJob) {
	rec := context.WithoutCancel(ctx)
	finish := func(ok bool, msg string) {
		giveUp := !ok && j.Attempts >= MaxAttempts
		result := "retry"
		switch {
		case ok:
			result = "delivered"
		case giveUp:
			result = "failed"
		}
		n.webhooks.Inc(j.EventType, result)
		err := n.DB.System(rec, func(tx *store.SystemTx) error {
			return tx.FinishWebhook(rec, j.ID, ok, giveUp, n.Now().Add(backoff(j.Attempts)), msg, n.Now())
		})
		if err != nil {
			n.Log.ErrorContext(rec, "recording webhook result failed", "delivery", j.ID, "err", err)
		}
	}
	if j.URL == "" || len(j.SecretEnc) == 0 {
		// The client removed its webhook; nothing to send to.
		n.webhooks.Inc(j.EventType, "no_target")
		_ = n.DB.System(rec, func(tx *store.SystemTx) error {
			return tx.FinishWebhook(rec, j.ID, false, true, n.Now(), "no webhook configured", n.Now())
		})
		return
	}
	secret, err := n.Keys.Decrypt(j.SecretEnc, j.SecretPurpose)
	if err != nil {
		n.Log.ErrorContext(ctx, "cannot decrypt webhook secret", "delivery", j.ID)
		finish(false, "internal error")
		return
	}
	body := []byte(j.Payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.URL, bytes.NewReader(body))
	if err != nil {
		finish(false, "webhook URL is not valid")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "lastmile-webhooks/1")
	req.Header.Set("X-Lastmile-Event", j.EventType)
	req.Header.Set("X-Lastmile-Delivery", j.ID)
	req.Header.Set(SignatureHeader, Sign(secret, n.Now(), body))

	resp, err := netguard.Do(ctx, n.HTTP, req, n.Guard)
	if err != nil {
		if ctx.Err() != nil {
			return // shutting down; the claim expires and it is retried
		}
		msg := "could not reach the webhook URL"
		if errors.Is(err, netguard.ErrBlockedAddress) || errors.Is(err, netguard.ErrBadURL) {
			msg = "webhook address is not allowed"
		}
		finish(false, msg)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		finish(true, "")
		return
	}
	finish(false, fmt.Sprintf("webhook URL returned HTTP %d", resp.StatusCode))
}

// Delivering email --------------------------------------------------------------

// DeliverEmails sends due emails.
func (n *Notifier) DeliverEmails(ctx context.Context) error {
	if n.Mail == nil {
		return nil
	}
	var jobs []store.EmailJob
	err := n.DB.System(ctx, func(tx *store.SystemTx) error {
		var err error
		// The claim outlasts the worst case for the batch (10 x 30 s), so
		// another server never sends the same email while this one works.
		jobs, err = tx.ClaimEmails(ctx, n.Now(), 6*time.Minute, 10)
		return err
	})
	if err != nil {
		return err
	}
	for _, j := range jobs {
		sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := n.Mail.Send(sendCtx, j.To, j.Subject, j.Body)
		cancel()
		if err != nil && ctx.Err() != nil {
			return nil
		}
		ok := err == nil
		giveUp := !ok && j.Attempts >= MaxAttempts
		msg := ""
		if err != nil {
			msg = "send failed"
			n.Log.WarnContext(ctx, "email send failed", "email", j.ID, "err", err)
		}
		result := map[bool]string{true: "sent", false: "retry"}[ok]
		if giveUp {
			result = "failed"
		}
		n.emails.Inc(result)
		rec := context.WithoutCancel(ctx)
		if err := n.DB.System(rec, func(tx *store.SystemTx) error {
			return tx.FinishEmail(rec, j.ID, ok, giveUp, n.Now().Add(backoff(j.Attempts)), msg, n.Now())
		}); err != nil {
			return err
		}
	}
	return nil
}

// Number hosting ----------------------------------------------------------------

// HostedSMSPayload is the webhook body for an SMS on a lent number.
type HostedSMSPayload struct {
	Event      string    `json:"event"`
	MessageID  string    `json:"message_id"`
	Number     string    `json:"number"`
	Sender     string    `json:"sender"`
	Body       string    `json:"body"`
	ReceivedAt time.Time `json:"received_at"`
	// Duplicate is true when the same text from the same sender already
	// arrived on this number within 10 minutes.
	Duplicate bool `json:"duplicate"`
}

// ForwardHosted is run for every newly stored SMS (as an ingest hook). If
// the SIM is lent to a platform, it queues the SMS for that platform,
// counts it for billing and deletes the body from the messages table.
func (n *Notifier) ForwardHosted(ctx context.Context, tx *store.SystemTx, r store.IngestResult, m store.IncomingSMS) error {
	if r.SIMID == nil {
		return nil
	}
	a, ok, err := tx.AllocationAt(ctx, *r.SIMID, r.ReceivedAt)
	if err != nil {
		return err
	}
	if !ok {
		// A hosting SIM that was not lent when this SMS arrived: nobody
		// should get it, so its text is deleted.
		hosting, err := tx.IsHostingSIM(ctx, *r.SIMID)
		if err != nil || !hosting {
			return err
		}
		return tx.ClearMessageBody(ctx, r.MessageID)
	}
	number, err := n.Keys.Decrypt(a.MSISDNEnc(), store.PurposeMSISDN)
	if err != nil {
		return err
	}
	payload := HostedSMSPayload{Event: "sms.received", MessageID: r.MessageID, Number: string(number),
		Sender: m.Sender, Body: m.Body, ReceivedAt: r.ReceivedAt, Duplicate: r.Duplicate}
	now := n.Now()
	if err := tx.QueueWebhook(ctx, a.ClientID, a.ID, "sms.received", "sms:"+r.MessageID, payload, now); err != nil {
		return err
	}
	if err := tx.MarkForwarded(ctx, r.MessageID); err != nil {
		return err
	}
	if err := tx.AddUsage(ctx, a.ClientID, now, "hosted_sms", 1); err != nil {
		return err
	}
	n.forwards.Inc()
	return nil
}
