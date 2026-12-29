package engine_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/engine"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/ingest"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/terms"
)

// phone is a simulated probe with one SIM in slot 0.
type phone struct {
	token  string
	number string
	id     string
}

// world is a complete running system: two phones (Safaricom and Airtel), a
// client with a plan, a fake client endpoint and the engine, sharing a
// controllable clock.
type world struct {
	t      *testing.T
	ctx    context.Context
	db     *store.DB
	raw    storetest.Raw
	mux    *http.ServeMux
	eng    *engine.Engine
	phones map[string]*phone // by network
	byNum  map[string]*phone
	client string
	plan   string

	mu        sync.Mutex
	now       time.Time
	mode      string // endpoint behaviour: deliver, silent, error, late, static, hang
	endpoint  *httptest.Server
	triggered int
}

func (w *world) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *world) advance(d time.Duration) {
	w.mu.Lock()
	w.now = w.now.Add(d)
	w.mu.Unlock()
}

func newWorld(t *testing.T) *world {
	t.Helper()
	db, raw := storetest.NewWithRaw(t)
	keys, _ := secure.NewKeys(bytes.Repeat([]byte{3}, 32))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := metrics.New()
	w := &world{t: t, ctx: context.Background(), db: db, raw: raw, now: time.Now().UTC().Truncate(time.Second),
		phones: map[string]*phone{}, byNum: map[string]*phone{}, mode: "deliver"}

	h := ingest.New(db, keys, log, reg, httpx.IPResolver{}, 100000, 100000)
	h.Now = w.clock
	w.mux = http.NewServeMux()
	h.Routes(w.mux)

	w.eng = engine.New(db, keys, log, reg, netguard.Options{AllowPrivate: true}, terms.Version, engine.Settings{})
	w.eng.Now = w.clock

	// The client's "send OTP" endpoint. Depending on the mode it makes the
	// phone receive the code, stays silent, fails, or delivers late.
	w.endpoint = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var req struct{ MSISDN, Ref string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.mu.Lock()
		mode := w.mode
		w.triggered++
		w.mu.Unlock()
		switch mode {
		case "hang":
			// No answer at all, as when our own network is down.
			hj, _ := rw.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
			return
		case "error":
			rw.WriteHeader(http.StatusServiceUnavailable)
			return
		case "deliver":
			w.receive(w.byNum[req.MSISDN], "BANKX", "Your login code is "+otp(), w.clock())
		case "static":
			w.receive(w.byNum[req.MSISDN], "BANKX", "Your login code is 111111", w.clock())
		case "late":
			w.receive(w.byNum[req.MSISDN], "BANKX", "Your login code is "+otp(), w.clock().Add(45*time.Second))
		case "new_sender":
			// A route on the way replaced the sender ID with a number.
			w.receive(w.byNum[req.MSISDN], "+447700900123", "Your login code is "+otp(), w.clock())
		case "new_text":
			// A route on the way added its own advert to the text.
			w.receive(w.byNum[req.MSISDN], "BANKX", "Your login code is "+otp()+" Win big at promo.example", w.clock())
		case "stranger":
			// Someone else's message, from another sender, with another text.
			w.receive(w.byNum[req.MSISDN], "SHOPY", "Your order code is "+otp(), w.clock())
		}
		_, _ = rw.Write([]byte(`{"message_id":"gw-1"}`))
	}))
	t.Cleanup(w.endpoint.Close)

	err := db.System(w.ctx, func(tx *store.SystemTx) error {
		for network, number := range map[string]string{"safaricom": "+254711000001", "airtel": "+254733000002"} {
			tok, p, err := tx.CreateProbe(w.ctx, "probe-"+network, "Nairobi")
			if err != nil {
				return err
			}
			if _, err := tx.AddSIM(w.ctx, keys, store.NewSIM{ProbeID: p.ID, Slot: 0, Network: network,
				MSISDN: number, Role: "shared", Owner: "company"}); err != nil {
				return err
			}
			ph := &phone{token: tok, number: number, id: p.ID}
			w.phones[network], w.byNum[number] = ph, ph
		}
		c, err := tx.CreateClient(w.ctx, "Bank X", "pilot", "noc@bankx.example")
		w.client = c.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	w.plan = w.addPlan(w.client, w.endpoint.URL, "BANKX")
	return w
}

// addPlan gives a client a Safaricom plan calling url, accepting senders
// that match senderPattern (empty: any sender).
func (w *world) addPlan(clientID, url, senderPattern string) string {
	w.t.Helper()
	cfg, _ := json.Marshal(map[string]string{
		"url": url, "method": "POST", "content_type": "application/json",
		"body_template":    `{"msisdn":"{{phone}}","ref":"{{run_id}}"}`,
		"message_id_field": "message_id",
	})
	var id string
	w.must(w.db.ForClient(w.ctx, clientID, func(tx *store.ClientTx) error {
		if err := tx.AcceptTerms(w.ctx, terms.Version, "test"); err != nil {
			return err
		}
		p, err := tx.CreatePlan(w.ctx, terms.Version, store.PlanInput{
			Name: "login OTP", TriggerKind: "http", TriggerConfig: cfg, SenderPattern: senderPattern,
			Networks: []string{"safaricom"}, IntervalSeconds: 60, LateAfterSeconds: 30, TimeoutSeconds: 120, Enabled: true,
		})
		id = p.ID
		return err
	}))
	return id
}

func (w *world) post(ph *phone, method, path string, body any) map[string]any {
	w.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Authorization", "Bearer "+ph.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	w.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		w.t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

// otp returns a fresh 6-digit code, as a real OTP sender would.
func otp() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%06d", (int(b[0])<<16|int(b[1])<<8|int(b[2]))%1000000)
}

func eventID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "evt-" + hex.EncodeToString(b)
}

// receive makes a phone report an incoming SMS.
func (w *world) receive(ph *phone, sender, body string, at time.Time) {
	w.post(ph, http.MethodPost, "/v1/probe/events", map[string]any{"events": []any{map[string]any{
		"event_id": eventID(), "type": "sms_received", "slot": 0, "sender": sender, "body": body, "received_at": at,
	}}})
}

func (w *world) heartbeats(networks ...string) {
	for _, n := range networks {
		w.post(w.phones[n], http.MethodPost, "/v1/probe/heartbeat", map[string]any{"phone_time": w.clock()})
	}
}

// phonesDoSelfTests lets each phone collect its self-test tasks, "send" them
// and, if deliver is set, makes the target phone receive them.
func (w *world) phonesDoSelfTests(deliver bool) int {
	n := 0
	for _, ph := range w.phones {
		out := w.post(ph, http.MethodGet, "/v1/probe/tasks", nil)
		for _, raw := range out["tasks"].([]any) {
			task := raw.(map[string]any)
			n++
			w.post(ph, http.MethodPost, "/v1/probe/events", map[string]any{"events": []any{map[string]any{
				"event_id": eventID(), "type": "sms_sent", "run_id": task["run_id"], "sent_at": w.clock(), "ok": true,
			}}})
			if deliver {
				w.receive(w.byNum[task["to"].(string)], ph.number, task["body"].(string), w.clock().Add(2*time.Second))
			}
		}
	}
	return n
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// cycle runs one full round: schedule, trigger, self-tests, match, then lets
// the test windows close and classifies everything.
func (w *world) cycle(deliverSelfTests bool, healthy ...string) {
	w.t.Helper()
	w.advance(61 * time.Second)
	w.heartbeats(healthy...)
	w.must(w.eng.Schedule(w.ctx))
	w.advance(31 * time.Second) // past the scheduling jitter
	w.must(w.eng.Trigger(w.ctx))
	w.phonesDoSelfTests(deliverSelfTests)
	w.must(w.eng.Match(w.ctx))
	w.must(w.eng.Classify(w.ctx))
	w.advance(260 * time.Second) // past every window and the expiry grace
	w.heartbeats(healthy...)
	w.must(w.eng.Match(w.ctx))
	w.must(w.eng.Classify(w.ctx))
	w.must(w.eng.ProbeHealth(w.ctx))
}

func (w *world) setMode(m string) {
	w.mu.Lock()
	w.mode = m
	w.mu.Unlock()
}

func (w *world) clientRuns() []store.Run {
	w.t.Helper()
	var runs []store.Run
	w.must(w.db.ForClient(w.ctx, w.client, func(tx *store.ClientTx) error {
		var err error
		runs, err = tx.ListRuns(w.ctx, "", w.clock().Add(time.Hour), 100)
		return err
	}))
	return runs
}

func (w *world) openIncidents() []store.Incident {
	w.t.Helper()
	var out []store.Incident
	w.must(w.db.System(w.ctx, func(tx *store.SystemTx) error {
		var err error
		out, err = tx.OpenIncidents(w.ctx)
		return err
	}))
	return out
}

func (w *world) enableSelfTests() {
	w.must(w.db.System(w.ctx, func(tx *store.SystemTx) error {
		_, err := tx.EnsureSelfTestPlans(w.ctx, []string{"safaricom", "airtel"}, 60, true)
		return err
	}))
}

// Tests ----------------------------------------------------------------------

func TestDeliveredRunIsMatchedAndMetered(t *testing.T) {
	w := newWorld(t)
	w.cycle(true, "safaricom", "airtel")

	runs := w.clientRuns()
	if len(runs) != 1 {
		t.Fatalf("got %d runs, want 1", len(runs))
	}
	r := runs[0]
	if r.Status != store.RunDelivered || r.Classification != "ok" || r.GatewayMessageID != "gw-1" {
		t.Fatalf("run: status %s, class %s, gateway %q", r.Status, r.Classification, r.GatewayMessageID)
	}
	if r.DelayMS == nil || *r.DelayMS > 1000 {
		t.Fatalf("delay %v", r.DelayMS)
	}
	// The OTP body is gone once matched.
	if n := w.raw.Count(`SELECT count(*) FROM messages WHERE body IS NOT NULL`); n != 0 {
		t.Errorf("%d message bodies kept after matching", n)
	}
	// One run was metered.
	if n := w.raw.Count(`SELECT coalesce(sum(count), 0)::int FROM usage_daily WHERE client_id = $1 AND metric = 'test_runs'`, w.client); n != 1 {
		t.Errorf("usage %d, want 1", n)
	}
}

func TestLateDelivery(t *testing.T) {
	w := newWorld(t)
	w.setMode("late")
	w.cycle(true, "safaricom", "airtel")
	if r := w.clientRuns()[0]; r.Status != store.RunLate || r.Classification == "" {
		t.Fatalf("got %s / %s, want late and classified", r.Status, r.Classification)
	}
}

func (w *world) expectText(text string) {
	w.raw.Exec(`UPDATE test_plans SET expected_text = $2 WHERE id = $1`, w.plan, text)
}

func TestContentCheckOffByDefault(t *testing.T) {
	w := newWorld(t)
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	// The plan names a sender, so the sender is checked; it gives no text.
	if r.Status != store.RunDelivered || r.ReceivedSender != "BANKX" || r.SenderChanged == nil || *r.SenderChanged || r.TextChanged != nil {
		t.Fatalf("run: %s, sender %q, sender changed %v, text changed %v", r.Status, r.ReceivedSender, r.SenderChanged, r.TextChanged)
	}
}

func TestUnchangedMessagePassesBothChecks(t *testing.T) {
	w := newWorld(t)
	w.expectText("Your login code is {code}")
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	if r.Status != store.RunDelivered || r.SenderChanged == nil || *r.SenderChanged || r.TextChanged == nil || *r.TextChanged {
		t.Fatalf("run: %s, sender changed %v, text changed %v", r.Status, r.SenderChanged, r.TextChanged)
	}
}

func TestChangedSenderIsDeliveredAndFlagged(t *testing.T) {
	w := newWorld(t)
	w.expectText("Your login code is {code}")
	w.setMode("new_sender")
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	if r.Status != store.RunDelivered || r.ReceivedSender != "447700900123" ||
		r.SenderChanged == nil || !*r.SenderChanged || r.TextChanged == nil || *r.TextChanged {
		t.Fatalf("run: %s, sender %q, sender changed %v, text changed %v", r.Status, r.ReceivedSender, r.SenderChanged, r.TextChanged)
	}
	if n := w.raw.Count(`SELECT count(*) FROM messages WHERE body IS NOT NULL`); n != 0 {
		t.Errorf("%d message bodies kept after matching", n)
	}
}

func TestChangedSenderWithoutExpectedTextIsMissing(t *testing.T) {
	// Without an expected text nothing ties a message from an unknown sender
	// to this client, so it is not claimed.
	w := newWorld(t)
	w.setMode("new_sender")
	w.cycle(true, "safaricom", "airtel")
	if r := w.clientRuns()[0]; r.Status != store.RunMissing {
		t.Fatalf("got %s, want missing", r.Status)
	}
}

func TestChangedTextIsFlagged(t *testing.T) {
	w := newWorld(t)
	w.expectText("Your login code is {code}")
	w.setMode("new_text")
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	if r.Status != store.RunDelivered || r.SenderChanged == nil || *r.SenderChanged || r.TextChanged == nil || !*r.TextChanged {
		t.Fatalf("run: %s, sender changed %v, text changed %v", r.Status, r.SenderChanged, r.TextChanged)
	}
}

func TestAStrangersMessageIsNeverClaimed(t *testing.T) {
	w := newWorld(t)
	w.expectText("Your login code is {code}")
	w.setMode("stranger")
	w.cycle(true, "safaricom", "airtel")
	if r := w.clientRuns()[0]; r.Status != store.RunMissing {
		t.Fatalf("got %s, want missing", r.Status)
	}
}

func (w *world) forwardReceipt(in store.ReceiptInput) bool {
	w.t.Helper()
	var found bool
	w.must(w.db.ForClient(w.ctx, w.client, func(tx *store.ClientTx) error {
		var err error
		found, err = tx.RecordReceipt(w.ctx, in, w.clock())
		return err
	}))
	return found
}

func TestReceiptThatAgreesWithThePhone(t *testing.T) {
	w := newWorld(t)
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	// The client's provider reported delivery a second before our phone got it.
	if !w.forwardReceipt(store.ReceiptInput{MessageID: "gw-1", Status: store.ReceiptDelivered, At: r.DeliveredAt.Add(-time.Second)}) {
		t.Fatal("receipt not matched by message ID")
	}
	if r = w.clientRuns()[0]; r.ReceiptStatus != store.ReceiptDelivered || r.ReceiptCheck != store.ReceiptOK {
		t.Fatalf("receipt %q, check %q", r.ReceiptStatus, r.ReceiptCheck)
	}
}

func TestReceiptForAMessageThatNeverArrived(t *testing.T) {
	w := newWorld(t)
	w.setMode("silent")
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	if r.Status != store.RunMissing {
		t.Fatalf("got %s, want missing", r.Status)
	}
	if !w.forwardReceipt(store.ReceiptInput{RunID: r.ID, Status: store.ReceiptDelivered, At: *r.SentAt}) {
		t.Fatal("receipt not matched by run ID")
	}
	if r = w.clientRuns()[0]; r.ReceiptCheck != store.ReceiptFalseDelivery {
		t.Fatalf("check %q, want false_delivery", r.ReceiptCheck)
	}
}

func TestReceiptFromAnotherClientIsIgnored(t *testing.T) {
	w := newWorld(t)
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	var other string
	w.must(w.db.System(w.ctx, func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(w.ctx, "Other", "pilot", "")
		other = c.ID
		return err
	}))
	w.must(w.db.ForClient(w.ctx, other, func(tx *store.ClientTx) error {
		for _, in := range []store.ReceiptInput{
			{RunID: r.ID, Status: store.ReceiptFailed, At: w.clock()},
			{MessageID: "gw-1", Status: store.ReceiptFailed, At: w.clock()},
		} {
			found, err := tx.RecordReceipt(w.ctx, in, w.clock())
			if err != nil {
				return err
			}
			if found {
				t.Error("another client's receipt was recorded on this client's run")
			}
		}
		return nil
	}))
	if r = w.clientRuns()[0]; r.ReceiptStatus != "" {
		t.Fatalf("receipt %q recorded", r.ReceiptStatus)
	}
}

func (w *world) qualityAlerts() []store.QualityAlert {
	w.t.Helper()
	var out []store.QualityAlert
	w.must(w.db.ForClient(w.ctx, w.client, func(tx *store.ClientTx) error {
		var err error
		out, err = tx.ListQualityAlerts(w.ctx, w.clock().Add(time.Hour), 100)
		return err
	}))
	return out
}

func TestFalseDeliveryReceiptRaisesOneAlert(t *testing.T) {
	w := newWorld(t)
	w.setMode("silent")
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	if r.Status != store.RunMissing || r.Classification == "" {
		t.Fatalf("run %s / %q, want missing and classified", r.Status, r.Classification)
	}
	// The receipt arrives after the run has been classified.
	w.forwardReceipt(store.ReceiptInput{RunID: r.ID, Status: store.ReceiptDelivered, At: *r.SentAt})
	w.must(w.eng.Classify(w.ctx))
	w.must(w.eng.Classify(w.ctx)) // reported once only
	as := w.qualityAlerts()
	if len(as) != 1 || as[0].Kind != store.AlertFalseDelivery || as[0].Runs != 1 || as[0].Network != "safaricom" {
		t.Fatalf("alerts: %+v", as)
	}
}

func TestHonestFailureReceiptRaisesNoAlert(t *testing.T) {
	w := newWorld(t)
	w.setMode("silent")
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	w.forwardReceipt(store.ReceiptInput{RunID: r.ID, Status: store.ReceiptFailed, At: *r.SentAt})
	w.must(w.eng.Classify(w.ctx))
	if as := w.qualityAlerts(); len(as) != 0 {
		t.Fatalf("alerts: %+v", as)
	}
}

func TestRepeatedSenderChangesRaiseOneAlert(t *testing.T) {
	w := newWorld(t)
	w.expectText("Your login code is {code}")
	w.setMode("new_sender")
	for i := 0; i < 2; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	if as := w.qualityAlerts(); len(as) != 0 {
		t.Fatalf("alert after only 2 changed messages: %+v", as)
	}
	for i := 0; i < 3; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	as := w.qualityAlerts()
	if len(as) != 1 || as[0].Kind != store.AlertContentChanged || as[0].Runs < 3 || as[0].SenderChanged != as[0].Runs || as[0].TextChanged != 0 {
		t.Fatalf("alerts: %+v", as)
	}
}

func TestSingleChangedMessageRaisesNoAlert(t *testing.T) {
	w := newWorld(t)
	w.expectText("Your login code is {code}")
	w.setMode("new_text")
	w.cycle(true, "safaricom", "airtel")
	w.setMode("deliver")
	for i := 0; i < 3; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	if as := w.qualityAlerts(); len(as) != 0 {
		t.Fatalf("alerts: %+v", as)
	}
}

func TestEndpointErrorIsTheClients(t *testing.T) {
	w := newWorld(t)
	w.setMode("error")
	w.cycle(true, "safaricom", "airtel")
	r := w.clientRuns()[0]
	if r.Status != store.RunFailed || r.Classification != "client" || r.TriggerStatus == nil || *r.TriggerStatus != 503 {
		t.Fatalf("got %s / %s / %v", r.Status, r.Classification, r.TriggerStatus)
	}
}

// The client's route fails while our self-tests succeed: blame the client,
// open an incident after 3 failures in a row, close it after 2 successes.
func TestClientFaultOpensAndClosesIncident(t *testing.T) {
	w := newWorld(t)
	w.enableSelfTests()
	w.setMode("silent")
	for i := 0; i < 4; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	runs := w.clientRuns()
	classes := map[string]int{}
	for _, r := range runs {
		classes[r.Classification]++
	}
	// The first run has too little self-test evidence; the rest are the client's.
	if classes["client"] < 3 {
		t.Fatalf("classifications %v, want at least 3 client", classes)
	}
	open := w.openIncidents()
	if len(open) != 1 || open[0].Scope != "client" || open[0].PlanID != w.plan {
		t.Fatalf("open incidents: %+v", open)
	}

	w.setMode("deliver")
	w.cycle(true, "safaricom", "airtel")
	if len(w.openIncidents()) != 1 {
		t.Fatal("incident closed after one success; needs two")
	}
	w.cycle(true, "safaricom", "airtel")
	if open := w.openIncidents(); len(open) != 0 {
		for _, r := range w.clientRuns() {
			t.Logf("run %s sent %v status %s class %s", r.ID[:8], r.SentAt, r.Status, r.Classification)
		}
		t.Fatalf("incident still open after recovery: %s", open[0].Cause)
	}
}

// The network fails our own self-tests too: blame the network, never the
// client, and open a network incident instead of a client one.
func TestNetworkFaultIsNotBlamedOnTheClient(t *testing.T) {
	w := newWorld(t)
	w.enableSelfTests()
	w.setMode("silent")
	for i := 0; i < 4; i++ {
		w.cycle(false, "safaricom", "airtel")
	}
	for _, r := range w.clientRuns() {
		if r.Classification == "client" {
			t.Fatalf("client blamed for a network fault: %+v", r)
		}
	}
	var scopes []string
	for _, i := range w.openIncidents() {
		scopes = append(scopes, i.Scope+":"+i.Network)
		if i.Scope == "client" {
			t.Fatalf("client incident opened for a network fault")
		}
	}
	if len(scopes) == 0 {
		t.Fatal("no network incident opened")
	}
}

// When the receiving phone goes quiet, its results are discarded, no new
// runs are put on it, and a probe incident opens until it returns.
func TestProbeDown(t *testing.T) {
	w := newWorld(t)
	w.setMode("silent")
	w.cycle(true, "safaricom", "airtel")
	// The Safaricom phone stops sending heartbeats. Its run in this cycle
	// was scheduled while it still looked healthy, but it went quiet during
	// the window, so the result is discarded as the probe's fault.
	w.cycle(true, "airtel")
	// By the next cycle it has been quiet for over 2 minutes: no new runs.
	w.cycle(true, "airtel")
	w.must(w.eng.ProbeHealth(w.ctx))

	runs := w.clientRuns()
	if len(runs) != 2 {
		t.Fatalf("got %d runs, want 2 (none scheduled on a dead phone)", len(runs))
	}
	if runs[0].Classification != "probe" {
		t.Fatalf("missing run on a dead phone classified %q, want probe", runs[0].Classification)
	}
	open := w.openIncidents()
	if len(open) != 1 || open[0].Scope != "probe" {
		t.Fatalf("open incidents: %+v", open)
	}
	w.heartbeats("safaricom")
	w.must(w.eng.ProbeHealth(w.ctx))
	if len(w.openIncidents()) != 0 {
		t.Fatal("probe incident not closed after the phone returned")
	}
}

// A self-test SMS from the wrong number, or without the run's token, must
// not count as delivered.
func TestSelfTestNeedsSenderAndToken(t *testing.T) {
	w := newWorld(t)
	w.enableSelfTests()
	w.setMode("deliver")
	w.advance(61 * time.Second)
	w.heartbeats("safaricom", "airtel")
	w.must(w.eng.Schedule(w.ctx))
	w.advance(31 * time.Second)
	// Phones collect and confirm tasks, but the SMS that arrive are forged.
	for _, ph := range w.phones {
		out := w.post(ph, http.MethodGet, "/v1/probe/tasks", nil)
		for _, raw := range out["tasks"].([]any) {
			task := raw.(map[string]any)
			w.post(ph, http.MethodPost, "/v1/probe/events", map[string]any{"events": []any{map[string]any{
				"event_id": eventID(), "type": "sms_sent", "run_id": task["run_id"], "sent_at": w.clock(), "ok": true,
			}}})
			target := w.byNum[task["to"].(string)]
			w.receive(target, "+254700000999", task["body"].(string), w.clock()) // wrong sender
			w.receive(target, ph.number, "lastmile check LMdeadbeef", w.clock()) // wrong token
		}
	}
	w.must(w.eng.Match(w.ctx))
	if n := w.raw.Count(`SELECT count(*) FROM test_runs WHERE status = 'delivered'`); n != 0 {
		t.Errorf("%d forged self-tests counted as delivered", n)
	}
}

// Another probe cannot report on a self-test it does not own.
func TestOnlyTheSendingProbeCanReport(t *testing.T) {
	w := newWorld(t)
	w.enableSelfTests()
	w.advance(61 * time.Second)
	w.heartbeats("safaricom", "airtel")
	w.must(w.eng.Schedule(w.ctx))
	w.advance(31 * time.Second)
	for network, ph := range w.phones {
		out := w.post(ph, http.MethodGet, "/v1/probe/tasks", nil)
		other := w.phones["airtel"]
		if network == "airtel" {
			other = w.phones["safaricom"]
		}
		for _, raw := range out["tasks"].([]any) {
			task := raw.(map[string]any)
			w.post(other, http.MethodPost, "/v1/probe/events", map[string]any{"events": []any{map[string]any{
				"event_id": eventID(), "type": "sms_sent", "run_id": task["run_id"], "sent_at": w.clock(), "ok": true,
			}}})
		}
	}
	if n := w.raw.Count(`SELECT count(*) FROM test_runs WHERE status = 'sent'`); n != 0 {
		t.Errorf("%d runs marked sent by the wrong probe", n)
	}
}

// Identical text on the same SIM within 10 minutes is one delivery made
// twice, so a client that sends the same static text every time gets its
// first test delivered and the repeat a few minutes later ignored. (Real
// OTPs differ every time; the API docs tell clients to keep texts unique.)
func TestRepeatedTextIsNotANewDelivery(t *testing.T) {
	w := newWorld(t)
	w.setMode("static")
	w.cycle(true, "safaricom", "airtel")
	w.cycle(true, "safaricom", "airtel")
	runs := w.clientRuns() // newest first
	if len(runs) != 2 || runs[1].Status != store.RunDelivered || runs[0].Status == store.RunDelivered {
		for _, r := range runs {
			t.Logf("%s %s", r.Status, r.Classification)
		}
		t.Fatal("want the first static message delivered and the repeat not counted")
	}
}

// Two clients waiting on the only Safaricom SIM: the second must not get
// it, so client Y's silent endpoint can never be "delivered" by Bank X's SMS.
func TestClientTestsNeverShareASIM(t *testing.T) {
	w := newWorld(t)
	var y string
	w.must(w.db.System(w.ctx, func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(w.ctx, "Client Y", "pilot", "")
		y = c.ID
		return err
	}))
	silent := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {}))
	defer silent.Close()
	w.addPlan(y, silent.URL, "") // any sender
	for i := 0; i < 3; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	if n := w.raw.Count(`SELECT count(*) FROM test_runs WHERE client_id = $1 AND status IN ('delivered', 'late')`, y); n != 0 {
		t.Fatalf("client Y counted %d deliveries from another client's messages", n)
	}
	if n := w.raw.Count(`SELECT count(*) FROM test_runs r JOIN messages m ON m.id = r.message_id WHERE r.client_id = $1`, y); n != 0 {
		t.Fatal("a message was matched across clients")
	}
}

// A client plan that accepts any sender must never count our own
// self-test SMS as its delivery.
func TestSelfTestSMSNeverCountsForAClient(t *testing.T) {
	w := newWorld(t)
	w.enableSelfTests()
	w.setMode("silent")
	w.must(w.db.ForClient(w.ctx, w.client, func(tx *store.ClientTx) error {
		p, err := tx.GetPlan(w.ctx, w.plan)
		if err != nil {
			return err
		}
		_, err = tx.UpdatePlan(w.ctx, terms.Version, p.ID, store.PlanInput{
			Name: p.Name, TriggerKind: p.TriggerKind, TriggerConfig: p.TriggerConfig, SenderPattern: "",
			Networks: p.Networks, IntervalSeconds: 60, LateAfterSeconds: 30, TimeoutSeconds: 120, Enabled: true,
		})
		return err
	}))
	for i := 0; i < 4; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	for _, r := range w.clientRuns() {
		if r.Status == store.RunDelivered || r.Status == store.RunLate {
			t.Fatalf("client run counted a self-test SMS: %+v", r)
		}
	}
}

// An SMS received inside the window but uploaded just after it closed (the
// phone was briefly offline) still counts.
func TestLateUploadWithinGraceCounts(t *testing.T) {
	w := newWorld(t)
	w.setMode("silent")
	w.advance(61 * time.Second)
	w.heartbeats("safaricom", "airtel")
	w.must(w.eng.Schedule(w.ctx))
	w.advance(31 * time.Second)
	w.must(w.eng.Trigger(w.ctx))
	receivedAt := w.clock().Add(100 * time.Second) // inside the 120 s window
	w.advance(125 * time.Second)                   // window closed; phone was offline
	w.heartbeats("safaricom", "airtel")
	w.must(w.eng.Match(w.ctx)) // must not expire yet
	w.receive(w.phones["safaricom"], "BANKX", "Your login code is "+otp(), receivedAt)
	w.must(w.eng.Match(w.ctx))
	w.must(w.eng.Classify(w.ctx))
	// Late, not missing. (Without self-tests there is no evidence to blame
	// anyone for the lateness, so it is classified unknown.)
	if r := w.clientRuns()[0]; r.Status != store.RunLate {
		t.Fatalf("got %s, want late (received in the window, uploaded after it)", r.Status)
	}
}

// No answer at all from the endpoint may be our own network: never the
// client's fault, never an incident.
func TestNoAnswerIsNotBlamedOnTheClient(t *testing.T) {
	w := newWorld(t)
	w.enableSelfTests()
	w.setMode("hang")
	for i := 0; i < 4; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	for _, r := range w.clientRuns() {
		if r.Classification != "unknown" {
			t.Fatalf("no-answer run classified %q, want unknown", r.Classification)
		}
	}
	for _, i := range w.openIncidents() {
		if i.Scope == "client" {
			t.Fatal("client incident opened because the endpoint did not answer")
		}
	}
}

// An open incident closes when its plan is disabled.
func TestIncidentClosesWhenPlanIsDisabled(t *testing.T) {
	w := newWorld(t)
	w.enableSelfTests()
	w.setMode("silent")
	for i := 0; i < 4; i++ {
		w.cycle(true, "safaricom", "airtel")
	}
	if len(w.openIncidents()) != 1 {
		t.Fatalf("setup: want one open incident, got %d", len(w.openIncidents()))
	}
	w.must(w.db.ForClient(w.ctx, w.client, func(tx *store.ClientTx) error {
		p, err := tx.GetPlan(w.ctx, w.plan)
		if err != nil {
			return err
		}
		_, err = tx.UpdatePlan(w.ctx, terms.Version, p.ID, store.PlanInput{
			Name: p.Name, TriggerKind: p.TriggerKind, TriggerConfig: p.TriggerConfig, SenderPattern: p.SenderPattern,
			Networks: p.Networks, IntervalSeconds: 60, LateAfterSeconds: 30, TimeoutSeconds: 120, Enabled: false,
		})
		return err
	}))
	w.must(w.eng.Classify(w.ctx))
	for _, i := range w.openIncidents() {
		if i.Scope == "client" {
			t.Fatal("incident stayed open after its plan was disabled")
		}
	}
	// It closed because we stopped looking, which must not read as "fixed",
	// and the evidence for opening it is still there.
	if n := w.raw.Count(`SELECT count(*) FROM incidents WHERE scope = 'client'
		AND classifier_inputs->>'closed_because' = $1 AND classifier_inputs->'inputs'->>'outcome' = 'missing'`, store.ClosedTestsStopped); n != 1 {
		t.Fatal("the reason for closing was not recorded")
	}
}
