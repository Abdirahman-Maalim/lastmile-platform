package notify_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/ingest"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/notify"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
)

// receiver is a client's webhook endpoint that checks every signature.
type receiver struct {
	mu      sync.Mutex
	secret  []byte
	status  int
	got     []map[string]any
	badSigs int
	srv     *httptest.Server
	now     func() time.Time // the receiver's clock, for signature freshness
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{status: 200, now: time.Now}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if notify.Verify(r.secret, req.Header.Get(notify.SignatureHeader), body, r.now(), 5*time.Minute) != nil {
			r.badSigs++
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		r.got = append(r.got, m)
		w.WriteHeader(r.status)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

type fakeMailer struct {
	mu   sync.Mutex
	sent []string
}

func (f *fakeMailer) Send(_ context.Context, to, subject, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, to+": "+subject)
	return nil
}

type env struct {
	db     *store.DB
	raw    storetest.Raw
	keys   *secure.Keys
	n      *notify.Notifier
	mail   *fakeMailer
	now    time.Time
	client string
	ctx    context.Context
}

func setup(t *testing.T) *env {
	t.Helper()
	db, raw := storetest.NewWithRaw(t)
	keys, _ := secure.NewKeys(bytes.Repeat([]byte{9}, 32))
	e := &env{db: db, raw: raw, keys: keys, mail: &fakeMailer{}, now: time.Now(), ctx: context.Background()}
	e.n = notify.New(db, keys, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(),
		netguard.Options{AllowPrivate: true}, e.mail, "owner@lastmile.example")
	e.n.Now = func() time.Time { return e.now }
	err := db.System(e.ctx, func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(e.ctx, "Bank X", "pilot", "noc@bankx.example")
		e.client = c.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// setWebhook points the client's webhook at r and gives r the secret.
func (e *env) setWebhook(t *testing.T, r *receiver) {
	secret := "test-webhook-secret-value-0123456789abcdef"
	enc, _ := e.keys.Encrypt([]byte(secret), store.PurposeClientWebhookSecret)
	e.must(t, e.db.ForClient(e.ctx, e.client, func(tx *store.ClientTx) error { return tx.SetWebhook(e.ctx, r.srv.URL, enc) }))
	r.secret = []byte(secret)
}

func TestIncidentAnnouncedBySignedWebhookAndEmail(t *testing.T) {
	e := setup(t)
	r := newReceiver(t)
	e.setWebhook(t, r)
	var planID string
	e.must(t, e.db.ForClient(e.ctx, e.client, func(tx *store.ClientTx) error {
		if err := tx.AcceptTerms(e.ctx, "v", "x"); err != nil {
			return err
		}
		p, err := tx.CreatePlan(e.ctx, "v", store.PlanInput{Name: "OTP", TriggerKind: "manual", Networks: []string{"safaricom"},
			IntervalSeconds: 300, LateAfterSeconds: 30, TimeoutSeconds: 300, Enabled: true})
		planID = p.ID
		return err
	}))
	e.must(t, e.db.System(e.ctx, func(tx *store.SystemTx) error {
		_, err := tx.OpenClientIncident(e.ctx, e.client, planID, "safaricom", "3 tests in a row failed", map[string]any{}, e.now)
		return err
	}))

	e.must(t, e.n.Announce(e.ctx))
	e.must(t, e.n.Announce(e.ctx)) // announcing again queues nothing new
	e.must(t, e.n.DeliverWebhooks(e.ctx))
	e.must(t, e.n.DeliverEmails(e.ctx))
	if len(r.got) != 1 || r.got[0]["event"] != "incident.opened" || r.badSigs != 0 {
		t.Fatalf("webhooks: %v (bad signatures %d)", r.got, r.badSigs)
	}
	if len(e.mail.sent) != 1 || e.mail.sent[0][:18] != "noc@bankx.example:" {
		t.Fatalf("emails: %v", e.mail.sent)
	}

	e.must(t, e.db.System(e.ctx, func(tx *store.SystemTx) error {
		_, err := tx.CloseClientIncident(e.ctx, planID, "safaricom", e.now)
		return err
	}))
	e.must(t, e.n.Announce(e.ctx))
	e.must(t, e.n.DeliverWebhooks(e.ctx))
	if len(r.got) != 2 || r.got[1]["event"] != "incident.closed" {
		t.Fatalf("close not announced: %v", r.got)
	}
	if n := e.raw.Count(`SELECT count(*) FROM webhook_deliveries WHERE payload IS NOT NULL`); n != 0 {
		t.Fatalf("%d delivered payloads kept", n)
	}
}

func TestQualityAlertAnnouncedOnce(t *testing.T) {
	e := setup(t)
	r := newReceiver(t)
	e.setWebhook(t, r)
	var planID string
	e.must(t, e.db.ForClient(e.ctx, e.client, func(tx *store.ClientTx) error {
		if err := tx.AcceptTerms(e.ctx, "v", "x"); err != nil {
			return err
		}
		p, err := tx.CreatePlan(e.ctx, "v", store.PlanInput{Name: "OTP", TriggerKind: "manual", Networks: []string{"airtel"},
			IntervalSeconds: 300, LateAfterSeconds: 30, TimeoutSeconds: 300, Enabled: true})
		planID = p.ID
		return err
	}))
	e.raw.Exec(`INSERT INTO quality_alerts (client_id, plan_id, network, kind, runs, first_at, last_at)
		VALUES ($1, $2, 'airtel', 'false_delivery', 2, now(), now())`, e.client, planID)

	e.must(t, e.n.Announce(e.ctx))
	e.must(t, e.n.Announce(e.ctx)) // announcing again queues nothing new
	e.must(t, e.n.DeliverWebhooks(e.ctx))
	e.must(t, e.n.DeliverEmails(e.ctx))
	if len(r.got) != 1 || r.got[0]["event"] != "alert.false_delivery" || r.badSigs != 0 {
		t.Fatalf("webhooks: %v (bad signatures %d)", r.got, r.badSigs)
	}
	alert, _ := r.got[0]["alert"].(map[string]any)
	if alert["runs"] != float64(2) || alert["plan_name"] != "OTP" || alert["network"] != "airtel" {
		t.Fatalf("alert payload: %v", alert)
	}
	if len(e.mail.sent) != 1 || !strings.Contains(e.mail.sent[0], "OTP: reported as delivered on Airtel, but never arrived") {
		t.Fatalf("emails: %v", e.mail.sent)
	}
}

func TestProbeIncidentGoesToTheOwner(t *testing.T) {
	e := setup(t)
	e.must(t, e.db.System(e.ctx, func(tx *store.SystemTx) error {
		_, p, err := tx.CreateProbe(e.ctx, "p1", "Nairobi")
		if err != nil {
			return err
		}
		_, err = tx.OpenProbeIncident(e.ctx, p.ID, "quiet", e.now)
		return err
	}))
	e.must(t, e.n.Announce(e.ctx))
	e.must(t, e.n.DeliverEmails(e.ctx))
	if len(e.mail.sent) != 1 || e.mail.sent[0][:22] != "owner@lastmile.example" {
		t.Fatalf("emails: %v", e.mail.sent)
	}
}

func TestWebhookRetriesThenGivesUp(t *testing.T) {
	e := setup(t)
	r := newReceiver(t)
	r.status = http.StatusInternalServerError
	r.now = func() time.Time { return e.now }
	e.setWebhook(t, r)
	e.must(t, e.db.System(e.ctx, func(tx *store.SystemTx) error {
		return tx.QueueWebhook(e.ctx, e.client, "", "incident.opened", "k1", map[string]any{"event": "incident.opened"}, e.now)
	}))
	for i := 0; i < notify.MaxAttempts+2; i++ {
		e.must(t, e.n.DeliverWebhooks(e.ctx))
		e.now = e.now.Add(2 * time.Hour)
	}
	if len(r.got) != notify.MaxAttempts {
		t.Fatalf("attempts %d, want %d", len(r.got), notify.MaxAttempts)
	}
	if n := e.raw.Count(`SELECT count(*) FROM webhook_deliveries WHERE status = 'failed' AND payload IS NULL`); n != 1 {
		t.Fatal("delivery not marked failed with its payload cleared")
	}
}

// An SMS on a lent number is forwarded to the platform, signed; its text is
// then gone from our database, and it is counted for billing.
func TestHostedSMSForwarded(t *testing.T) {
	e := setup(t)
	r := newReceiver(t)
	var token string
	e.must(t, e.db.System(e.ctx, func(tx *store.SystemTx) error {
		tok, p, err := tx.CreateProbe(e.ctx, "p1", "Nairobi")
		if err != nil {
			return err
		}
		token = tok
		sim, err := tx.AddSIM(e.ctx, e.keys, store.NewSIM{ProbeID: p.ID, Slot: 0, Network: "airtel",
			MSISDN: "+254733444555", Role: "hosting", Owner: "company"})
		if err != nil {
			return err
		}
		secret, _, err := tx.CreateAllocation(e.ctx, e.keys, e.client, sim.ID, r.srv.URL, e.now)
		r.secret = []byte(secret)
		return err
	}))

	h := ingest.New(e.db, e.keys, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), httpx.IPResolver{}, 1000, 1000)
	h.OnSMS = append(h.OnSMS, e.n.ForwardHosted)
	mux := http.NewServeMux()
	h.Routes(mux)
	post := func(path string, body any) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	post("/v1/probe/heartbeat", map[string]any{"phone_time": time.Now()})
	post("/v1/probe/events", map[string]any{"events": []any{map[string]any{
		"event_id": "evt-hosted-0001", "type": "sms_received", "slot": 0, "sender": "TELQ",
		"body": "TelQ test 98765", "received_at": time.Now(),
	}}})
	e.must(t, e.n.DeliverWebhooks(e.ctx))

	if len(r.got) != 1 || r.got[0]["body"] != "TelQ test 98765" || r.got[0]["number"] != "+254733444555" || r.badSigs != 0 {
		t.Fatalf("forwarded: %v (bad signatures %d)", r.got, r.badSigs)
	}
	if n := e.raw.Count(`SELECT count(*) FROM messages WHERE body IS NOT NULL`); n != 0 {
		t.Fatal("forwarded SMS text kept in messages")
	}
	if n := e.raw.Count(`SELECT count(*) FROM webhook_deliveries WHERE payload IS NOT NULL`); n != 0 {
		t.Fatal("forwarded SMS text kept in the outbox")
	}
	if n := e.raw.Count(`SELECT coalesce(sum(count),0)::int FROM usage_daily WHERE metric = 'hosted_sms'`); n != 1 {
		t.Fatalf("hosted usage %d, want 1", n)
	}
}

// A plan name at the 200-character limit must not stop alerts (it once made
// the email subject too long, which blocked every announcement).
func TestLongPlanNameDoesNotBlockAlerts(t *testing.T) {
	e := setup(t)
	var planID string
	long := ""
	for len([]rune(long)) < 200 {
		long += "ü"
	}
	e.must(t, e.db.ForClient(e.ctx, e.client, func(tx *store.ClientTx) error {
		if err := tx.AcceptTerms(e.ctx, "v", "x"); err != nil {
			return err
		}
		p, err := tx.CreatePlan(e.ctx, "v", store.PlanInput{Name: long, TriggerKind: "manual", Networks: []string{"safaricom"},
			IntervalSeconds: 300, LateAfterSeconds: 30, TimeoutSeconds: 300, Enabled: true})
		planID = p.ID
		return err
	}))
	e.must(t, e.db.System(e.ctx, func(tx *store.SystemTx) error {
		_, err := tx.OpenClientIncident(e.ctx, e.client, planID, "safaricom", "x", map[string]any{}, e.now)
		return err
	}))
	e.must(t, e.n.Announce(e.ctx))
	e.must(t, e.n.DeliverEmails(e.ctx))
	if len(e.mail.sent) != 1 {
		t.Fatalf("email not sent for a long plan name: %v", e.mail.sent)
	}
}

// An SMS that arrived while a number was lent to platform A, but uploaded
// after the number moved to platform B, goes to A, never B.
func TestHostedSMSGoesToThePlatformAtArrival(t *testing.T) {
	e := setup(t)
	rA, rB := newReceiver(t), newReceiver(t)
	var platformB, simID, token string
	start := time.Now().Add(-time.Hour)
	e.must(t, e.db.System(e.ctx, func(tx *store.SystemTx) error {
		b, err := tx.CreateClient(e.ctx, "Platform B", "pilot", "")
		if err != nil {
			return err
		}
		platformB = b.ID
		tok, p, err := tx.CreateProbe(e.ctx, "p1", "Nairobi")
		if err != nil {
			return err
		}
		token = tok
		sim, err := tx.AddSIM(e.ctx, e.keys, store.NewSIM{ProbeID: p.ID, Slot: 0, Network: "airtel",
			MSISDN: "+254733444666", Role: "hosting", Owner: "company"})
		if err != nil {
			return err
		}
		simID = sim.ID
		secretA, a, err := tx.CreateAllocation(e.ctx, e.keys, e.client, simID, rA.srv.URL, start)
		if err != nil {
			return err
		}
		rA.secret = []byte(secretA)
		if err := tx.EndAllocation(e.ctx, a.ID, start.Add(30*time.Minute)); err != nil {
			return err
		}
		secretB, _, err := tx.CreateAllocation(e.ctx, e.keys, platformB, simID, rB.srv.URL, start.Add(31*time.Minute))
		rB.secret = []byte(secretB)
		return err
	}))
	h := ingest.New(e.db, e.keys, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), httpx.IPResolver{}, 1000, 1000)
	h.OnSMS = append(h.OnSMS, e.n.ForwardHosted)
	mux := http.NewServeMux()
	h.Routes(mux)
	post := func(body any) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/v1/probe/events", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
	// Received during A's allocation, uploaded now (during B's).
	post(map[string]any{"events": []any{
		map[string]any{"event_id": "evt-late-a-01", "type": "sms_received", "slot": 0, "sender": "BANK",
			"body": "A's OTP 4242", "received_at": start.Add(10 * time.Minute)},
		// The same text again a minute later: forwarded too, marked duplicate.
		map[string]any{"event_id": "evt-late-a-02", "type": "sms_received", "slot": 0, "sender": "BANK",
			"body": "A's OTP 4242", "received_at": start.Add(11 * time.Minute)},
		// Arrived between the two allocations: nobody gets it.
		map[string]any{"event_id": "evt-gap-0001", "type": "sms_received", "slot": 0, "sender": "X",
			"body": "between allocations", "received_at": start.Add(30*time.Minute + 20*time.Second)},
	}})
	e.must(t, e.n.DeliverWebhooks(e.ctx))
	if len(rB.got) != 0 {
		t.Fatalf("platform B received another platform's SMS: %v", rB.got)
	}
	dups := 0
	for _, m := range rA.got {
		if m["duplicate"] == true {
			dups++
		}
	}
	if len(rA.got) != 2 || dups != 1 {
		t.Fatalf("platform A: %v", rA.got)
	}
	if n := e.raw.Count(`SELECT count(*) FROM messages WHERE body IS NOT NULL`); n != 0 {
		t.Fatalf("%d message texts kept on a hosting SIM", n)
	}
}
