// Package api is the client API: clients manage their test plans, read
// results and incidents, set where alerts go, and (for testing platforms)
// list the numbers lent to them. Every request is authenticated with the
// client's API key, and every handler works inside a transaction that can
// only see that client's data.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/engine"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/sms"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/trigger"
)

// Handler serves the client API.
type Handler struct {
	DB       *store.DB
	Keys     *secure.Keys
	Log      *slog.Logger
	Guard    netguard.Options
	Terms    string
	Limiter  *httpx.Limiter // per API key
	AuthFail *httpx.Limiter // per IP
	IPs      httpx.IPResolver
	Now      func() time.Time

	requests *metrics.Counter
}

// New builds the handler.
func New(db *store.DB, keys *secure.Keys, log *slog.Logger, reg *metrics.Registry, ips httpx.IPResolver, guard netguard.Options, termsVersion string, perMinute int) *Handler {
	return &Handler{
		DB: db, Keys: keys, Log: log, Guard: guard, Terms: termsVersion, IPs: ips, Now: time.Now,
		Limiter:  httpx.NewLimiter(perMinute),
		AuthFail: httpx.NewLimiter(20),
		requests: reg.NewCounter("lastmile_api_requests_total", "Client API requests by route and status class.", "route", "status"),
	}
}

// Routes registers the client API.
func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("GET /v1/me", h.auth(h.me))
	mux.Handle("POST /v1/terms/accept", h.auth(h.acceptTerms))
	mux.Handle("PUT /v1/settings/alert-email", h.auth(h.setAlertEmail))
	mux.Handle("PUT /v1/settings/webhook", h.auth(h.setWebhook))
	mux.Handle("DELETE /v1/settings/webhook", h.auth(h.deleteWebhook))
	mux.Handle("GET /v1/webhook-deliveries", h.auth(h.listDeliveries))
	mux.Handle("GET /v1/plans", h.auth(h.listPlans))
	mux.Handle("POST /v1/plans", h.auth(h.createPlan))
	mux.Handle("GET /v1/plans/{id}", h.auth(h.getPlan))
	mux.Handle("PUT /v1/plans/{id}", h.auth(h.updatePlan))
	mux.Handle("DELETE /v1/plans/{id}", h.auth(h.deletePlan))
	mux.Handle("GET /v1/runs", h.auth(h.listRuns))
	mux.Handle("POST /v1/receipts", h.auth(h.postReceipts))
	mux.Handle("GET /v1/incidents", h.auth(h.listIncidents))
	mux.Handle("GET /v1/alerts", h.auth(h.listAlerts))
	mux.Handle("GET /v1/usage", h.auth(h.usage))
	mux.Handle("GET /v1/hosting/numbers", h.auth(h.hostedNumbers))
}

// caller is the authenticated client.
type caller struct {
	clientID string
	keyID    string
}

func (c caller) actor() string { return "key:" + c.keyID }

type clientHandler func(w http.ResponseWriter, r *http.Request, c caller)

func (h *Handler) auth(next clientHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &heldResponse{ResponseWriter: w, status: http.StatusOK}
		defer func() { h.requests.Inc(r.Pattern, strconv.Itoa(rec.status/100)+"xx") }()
		h.serve(rec, r, next)
		rec.send()
	})
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, next clientHandler) {
	ip := httpx.IPKey(h.IPs.ClientIP(r))
	if h.AuthFail.Exhausted(ip) {
		w.Header().Set("Retry-After", "60")
		httpx.WriteError(w, http.StatusTooManyRequests, "too many failed attempts")
		return
	}
	token, ok := httpx.BearerToken(r)
	if !ok {
		h.authFailed(w, ip)
		return
	}
	var c caller
	err := h.DB.System(r.Context(), func(tx *store.SystemTx) error {
		var err error
		c.clientID, c.keyID, err = tx.AuthenticateAPIKey(r.Context(), token)
		return err
	})
	if errors.Is(err, store.ErrUnauthorized) {
		h.authFailed(w, ip)
		return
	}
	if err != nil {
		httpx.Internal(w, r, h.Log, err)
		return
	}
	if !h.Limiter.Allow(c.keyID) {
		w.Header().Set("Retry-After", "10")
		httpx.WriteError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}
	next(w, r, c)
}

func (h *Handler) authFailed(w http.ResponseWriter, ip string) {
	if !h.AuthFail.Allow(ip) {
		w.Header().Set("Retry-After", "60")
		httpx.WriteError(w, http.StatusTooManyRequests, "too many failed attempts")
		return
	}
	httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
}

// heldResponse keeps a response back until the handler has finished. A
// handler writes its success answer inside the database transaction; if the
// commit then fails, inClient drops that answer and reports the error, so
// nobody is told a change was saved when it was not.
type heldResponse struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (s *heldResponse) WriteHeader(code int)        { s.status = code }
func (s *heldResponse) Write(b []byte) (int, error) { return s.body.Write(b) }
func (s *heldResponse) drop()                       { s.status = http.StatusOK; s.body.Reset() }
func (s *heldResponse) send() {
	s.ResponseWriter.WriteHeader(s.status)
	if s.body.Len() > 0 {
		_, _ = s.ResponseWriter.Write(s.body.Bytes())
	}
}

// inClient runs fn in the caller's client-scoped transaction and maps store
// errors to responses. fn writes the success response itself.
func (h *Handler) inClient(w http.ResponseWriter, r *http.Request, c caller, fn func(ctx context.Context, tx *store.ClientTx) error) {
	err := h.DB.ForClient(r.Context(), c.clientID, func(tx *store.ClientTx) error { return fn(r.Context(), tx) })
	if err == nil {
		return
	}
	if held, ok := w.(*heldResponse); ok {
		held.drop()
	}
	var bad badRequest
	switch {
	case errors.As(err, &bad):
		httpx.WriteError(w, http.StatusBadRequest, string(bad))
	case errors.Is(err, store.ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrConflict):
		httpx.WriteError(w, http.StatusConflict, "conflicts with an existing item")
	case errors.Is(err, store.ErrTermsNotAccepted):
		httpx.WriteError(w, http.StatusForbidden, "accept the current terms of use first (POST /v1/terms/accept)")
	default:
		httpx.Internal(w, r, h.Log, err)
	}
}

// badRequest is a validation error whose text is safe to show the caller.
type badRequest string

func (b badRequest) Error() string { return string(b) }

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := httpx.DecodeJSON(w, r, dst); err != nil {
		msg := "invalid JSON request: check field names and types"
		if errors.Is(err, httpx.ErrContentType) {
			msg = err.Error()
		}
		httpx.WriteError(w, http.StatusBadRequest, msg)
		return false
	}
	return true
}

// Account and settings -----------------------------------------------------------

type meResponse struct {
	store.Client
	CurrentTerms  string `json:"current_terms_version"`
	TermsAccepted bool   `json:"terms_accepted"`
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request, c caller) {
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		cl, err := tx.Client(ctx)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, meResponse{Client: cl, CurrentTerms: h.Terms, TermsAccepted: cl.TermsVersion == h.Terms})
		return nil
	})
}

func (h *Handler) acceptTerms(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct {
		Version    string `json:"version"`
		AcceptedBy string `json:"accepted_by"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Version != h.Terms {
		httpx.WriteError(w, http.StatusBadRequest, "version must be the current terms version: "+h.Terms)
		return
	}
	name := strings.TrimSpace(req.AcceptedBy)
	if name == "" || utf8.RuneCountInString(name) > 200 || hasControl(name) {
		httpx.WriteError(w, http.StatusBadRequest, "accepted_by must name the person accepting (1 to 200 characters)")
		return
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		if err := tx.AcceptTerms(ctx, req.Version, name); err != nil {
			return err
		}
		if err := tx.Audit(ctx, c.actor(), "terms.accept", map[string]any{"version": req.Version, "by": name}); err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"terms_version": req.Version})
		return nil
	})
}

func (h *Handler) setAlertEmail(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct {
		Email string `json:"email"`
	}
	if !decode(w, r, &req) {
		return
	}
	email := strings.TrimSpace(req.Email)
	if email != "" {
		a, err := mail.ParseAddress(email)
		if err != nil || a.Address != email || len(email) > 320 {
			httpx.WriteError(w, http.StatusBadRequest, "email must be a plain address like noc@example.com, or empty to turn email alerts off")
			return
		}
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		if err := tx.SetAlertEmail(ctx, email); err != nil {
			return err
		}
		if err := tx.Audit(ctx, c.actor(), "settings.alert_email", nil); err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"email": email})
		return nil
	})
}

func (h *Handler) setWebhook(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct {
		URL string `json:"url"`
	}
	if !decode(w, r, &req) {
		return
	}
	if _, err := netguard.ValidateURL(req.URL, h.Guard); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "url must be a public https address")
		return
	}
	secret, err := secure.RandomSecret()
	if err != nil {
		httpx.Internal(w, r, h.Log, err)
		return
	}
	enc, err := h.Keys.Encrypt([]byte(secret), store.PurposeClientWebhookSecret)
	if err != nil {
		httpx.Internal(w, r, h.Log, err)
		return
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		if err := tx.SetWebhook(ctx, req.URL, enc); err != nil {
			return err
		}
		if err := tx.Audit(ctx, c.actor(), "settings.webhook", nil); err != nil {
			return err
		}
		// The secret is shown once, now. Setting the webhook again makes a
		// new secret.
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"url": req.URL, "signing_secret": secret})
		return nil
	})
}

func (h *Handler) deleteWebhook(w http.ResponseWriter, r *http.Request, c caller) {
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		if err := tx.SetWebhook(ctx, "", nil); err != nil {
			return err
		}
		if err := tx.Audit(ctx, c.actor(), "settings.webhook_delete", nil); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (h *Handler) listDeliveries(w http.ResponseWriter, r *http.Request, c caller) {
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		ds, err := tx.ListWebhookDeliveries(ctx, 100)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"deliveries": orEmpty(ds)})
		return nil
	})
}

// Plans ---------------------------------------------------------------------------

// planRequest is the body of POST and PUT /v1/plans.
type planRequest struct {
	Name             string              `json:"name"`
	TriggerKind      string              `json:"trigger_kind"`
	Trigger          *trigger.HTTPConfig `json:"trigger"`
	TriggerSecret    *string             `json:"trigger_secret"` // write-only; "" removes it
	SenderPattern    string              `json:"sender_pattern"`
	CodePattern      string              `json:"code_pattern"`
	ExpectedText     string              `json:"expected_text"`
	Networks         []string            `json:"networks"`
	IntervalSeconds  int                 `json:"interval_seconds"`
	LateAfterSeconds int                 `json:"late_after_seconds"`
	TimeoutSeconds   int                 `json:"timeout_seconds"`
	Enabled          *bool               `json:"enabled"`
}

var allNetworks = []string{"safaricom", "airtel", "telkom"}

// toInput validates a plan request and turns it into store input.
func (h *Handler) toInput(req planRequest) (store.PlanInput, error) {
	in := store.PlanInput{
		Name:             strings.TrimSpace(req.Name),
		TriggerKind:      req.TriggerKind,
		SenderPattern:    strings.TrimSpace(req.SenderPattern),
		CodePattern:      req.CodePattern,
		ExpectedText:     strings.TrimSpace(req.ExpectedText),
		IntervalSeconds:  req.IntervalSeconds,
		LateAfterSeconds: req.LateAfterSeconds,
		TimeoutSeconds:   req.TimeoutSeconds,
		Enabled:          req.Enabled == nil || *req.Enabled,
	}
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 200 || hasControl(in.Name) {
		return in, badRequest("name must be 1 to 200 characters")
	}
	switch req.TriggerKind {
	case "http":
		if req.Trigger == nil {
			return in, badRequest("trigger is required for trigger_kind http")
		}
		cfg := *req.Trigger
		if err := cfg.Validate(h.Guard); err != nil {
			return in, badRequest("trigger: " + safeTriggerError(err))
		}
		b, _ := json.Marshal(cfg)
		in.TriggerConfig = b
	case "manual":
		if req.Trigger != nil || (req.TriggerSecret != nil && *req.TriggerSecret != "") {
			return in, badRequest("trigger and trigger_secret must be empty for trigger_kind manual")
		}
		in.ClearSecret = true // a manual plan never calls anyone
	default:
		return in, badRequest("trigger_kind must be http or manual")
	}
	if req.TriggerSecret != nil {
		switch s := *req.TriggerSecret; {
		case s == "":
			in.ClearSecret = true
		case len(s) > 1000 || hasControl(s):
			return in, badRequest("trigger_secret must be at most 1000 printable characters")
		default:
			enc, err := h.Keys.Encrypt([]byte(s), store.PurposeTriggerSecret)
			if err != nil {
				return in, err
			}
			in.TriggerSecretEnc = enc
		}
	}
	if len(in.SenderPattern) > 64 || hasControl(in.SenderPattern) {
		return in, badRequest("sender_pattern must be at most 64 characters")
	}
	if utf8.RuneCountInString(in.ExpectedText) > sms.MaxExpectedTextLength || !utf8.ValidString(in.ExpectedText) ||
		hasControlExceptNewline(in.ExpectedText) {
		return in, badRequest("expected_text must be at most 500 characters of text")
	}
	if _, err := sms.CompilePattern(in.CodePattern); err != nil {
		return in, badRequest("code_pattern is not a valid regular expression of at most 200 characters")
	}
	if len(req.Networks) == 0 {
		return in, badRequest("networks must list at least one of safaricom, airtel, telkom")
	}
	for _, n := range req.Networks {
		if !slices.Contains(allNetworks, n) {
			return in, badRequest("networks may only contain safaricom, airtel, telkom")
		}
		if !slices.Contains(in.Networks, n) {
			in.Networks = append(in.Networks, n)
		}
	}
	if in.IntervalSeconds == 0 {
		in.IntervalSeconds = 600
	}
	if in.LateAfterSeconds == 0 {
		in.LateAfterSeconds = 30
	}
	if in.TimeoutSeconds == 0 {
		in.TimeoutSeconds = 300
	}
	switch {
	case in.IntervalSeconds < 60 || in.IntervalSeconds > 86400:
		return in, badRequest("interval_seconds must be 60 to 86400")
	case in.TimeoutSeconds < 30 || in.TimeoutSeconds > 3600:
		return in, badRequest("timeout_seconds must be 30 to 3600")
	case in.LateAfterSeconds < 1 || in.LateAfterSeconds >= in.TimeoutSeconds:
		return in, badRequest("late_after_seconds must be at least 1 and less than timeout_seconds")
	}
	return in, nil
}

// safeTriggerError turns trigger validation errors into caller-safe text.
func safeTriggerError(err error) string {
	switch {
	case errors.Is(err, netguard.ErrBlockedAddress), errors.Is(err, netguard.ErrBadURL):
		return "url must be a public https address (ports 443 or 8443)"
	default:
		return err.Error() // messages from trigger.Validate are written for callers
	}
}

func (h *Handler) listPlans(w http.ResponseWriter, r *http.Request, c caller) {
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		ps, err := tx.ListPlans(ctx)
		if err != nil {
			return err
		}
		for i := range ps {
			ps[i] = withWarnings(ps[i])
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"plans": orEmpty(ps)})
		return nil
	})
}

func (h *Handler) createPlan(w http.ResponseWriter, r *http.Request, c caller) {
	var req planRequest
	if !decode(w, r, &req) {
		return
	}
	in, err := h.toInput(req)
	if err != nil {
		h.writeInputError(w, r, err)
		return
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		p, err := tx.CreatePlan(ctx, h.Terms, in)
		if err != nil {
			return err
		}
		if err := tx.Audit(ctx, c.actor(), "plan.create", map[string]any{"plan_id": p.ID}); err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusCreated, withWarnings(p))
		return nil
	})
}

// withWarnings notes plan settings that won't run the way they read. Each
// test has its SIM to itself until its timeout and grace have passed, so a
// shorter interval doesn't make tests more frequent.
func withWarnings(p store.Plan) store.Plan {
	gap := p.TimeoutSeconds + int(engine.DefaultExpiryGrace/time.Second)
	if p.IntervalSeconds < gap {
		p.Warnings = append(p.Warnings, fmt.Sprintf(
			"interval_seconds (%d) is shorter than timeout_seconds plus %d seconds of grace, so each SIM is tested about every %d seconds, not every %d",
			p.IntervalSeconds, int(engine.DefaultExpiryGrace/time.Second), gap, p.IntervalSeconds))
	}
	if p.SenderPattern == "" {
		p.Warnings = append(p.Warnings, "sender_pattern is empty, so any SMS with a code in it, even an advert, can count as your message; set your sender ID")
	}
	return p
}

func (h *Handler) writeInputError(w http.ResponseWriter, r *http.Request, err error) {
	var bad badRequest
	if errors.As(err, &bad) {
		httpx.WriteError(w, http.StatusBadRequest, string(bad))
		return
	}
	httpx.Internal(w, r, h.Log, err)
}

func (h *Handler) getPlan(w http.ResponseWriter, r *http.Request, c caller) {
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		p, err := tx.GetPlan(ctx, r.PathValue("id"))
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, withWarnings(p))
		return nil
	})
}

func (h *Handler) updatePlan(w http.ResponseWriter, r *http.Request, c caller) {
	var req planRequest
	if !decode(w, r, &req) {
		return
	}
	in, err := h.toInput(req)
	if err != nil {
		h.writeInputError(w, r, err)
		return
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		p, err := tx.UpdatePlan(ctx, h.Terms, r.PathValue("id"), in)
		if err != nil {
			return err
		}
		if err := tx.Audit(ctx, c.actor(), "plan.update", map[string]any{"plan_id": p.ID}); err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, withWarnings(p))
		return nil
	})
}

func (h *Handler) deletePlan(w http.ResponseWriter, r *http.Request, c caller) {
	id := r.PathValue("id")
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		if err := tx.DeletePlan(ctx, id); err != nil {
			return err
		}
		if err := tx.Audit(ctx, c.actor(), "plan.delete", map[string]any{"plan_id": id}); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// Results -------------------------------------------------------------------------

// page reads ?before=RFC3339 and ?limit=1..500 for newest-first listings.
func (h *Handler) page(r *http.Request) (time.Time, int, error) {
	before := h.Now().Add(time.Hour)
	if v := r.URL.Query().Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return before, 0, badRequest("before must be an RFC 3339 time")
		}
		before = t
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			return before, 0, badRequest("limit must be 1 to 500")
		}
		limit = n
	}
	return before, limit, nil
}

func (h *Handler) listRuns(w http.ResponseWriter, r *http.Request, c caller) {
	before, limit, err := h.page(r)
	if err != nil {
		h.writeInputError(w, r, err)
		return
	}
	planID := r.URL.Query().Get("plan_id")
	if planID != "" && !store.ValidID(planID) {
		httpx.WriteError(w, http.StatusBadRequest, "plan_id is not valid")
		return
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		runs, err := tx.ListRuns(ctx, planID, before, limit)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"runs": orEmpty(runs)})
		return nil
	})
}

// maxReceipts is how many receipts one POST /v1/receipts may carry.
const maxReceipts = 100

// postReceipts takes delivery receipts the client's SMS provider gave for
// test messages, so they can be compared with what our phones saw.
func (h *Handler) postReceipts(w http.ResponseWriter, r *http.Request, c caller) {
	var req struct {
		Receipts []struct {
			RunID     string     `json:"run_id"`
			MessageID string     `json:"message_id"`
			Status    string     `json:"status"`
			At        *time.Time `json:"at"`
		} `json:"receipts"`
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.Receipts) == 0 || len(req.Receipts) > maxReceipts {
		httpx.WriteError(w, http.StatusBadRequest, "receipts must hold 1 to 100 receipts")
		return
	}
	now := h.Now()
	ins := make([]store.ReceiptInput, len(req.Receipts))
	for i, rc := range req.Receipts {
		in := store.ReceiptInput{RunID: strings.TrimSpace(rc.RunID), MessageID: strings.TrimSpace(rc.MessageID)}
		where := fmt.Sprintf("receipts[%d]: ", i)
		if (in.RunID == "") == (in.MessageID == "") {
			httpx.WriteError(w, http.StatusBadRequest, where+"give exactly one of run_id and message_id")
			return
		}
		if len(in.MessageID) > 200 || hasControl(in.MessageID) {
			httpx.WriteError(w, http.StatusBadRequest, where+"message_id must be at most 200 printable characters")
			return
		}
		switch strings.ToLower(strings.TrimSpace(rc.Status)) {
		case "delivered", "delivrd":
			in.Status = store.ReceiptDelivered
		case "failed", "undelivered", "undeliv", "rejected", "rejectd", "expired":
			in.Status = store.ReceiptFailed
		default:
			httpx.WriteError(w, http.StatusBadRequest, where+"status must be delivered or failed (send only final receipts)")
			return
		}
		switch {
		case rc.At != nil:
			in.At = *rc.At
		case in.Status == store.ReceiptDelivered:
			httpx.WriteError(w, http.StatusBadRequest, where+"at is required for a delivered receipt")
			return
		default:
			in.At = now
		}
		if in.At.After(now.Add(time.Hour)) || in.At.Before(now.AddDate(0, 0, -30)) {
			httpx.WriteError(w, http.StatusBadRequest, where+"at must be within the last 30 days")
			return
		}
		ins[i] = in
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		accepted := 0
		unknown := []int{}
		for i, in := range ins {
			found, err := tx.RecordReceipt(ctx, in, now)
			if err != nil {
				return err
			}
			if found {
				accepted++
			} else {
				unknown = append(unknown, i)
			}
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"accepted": accepted, "unknown": unknown})
		return nil
	})
}

func (h *Handler) listAlerts(w http.ResponseWriter, r *http.Request, c caller) {
	before, limit, err := h.page(r)
	if err != nil {
		h.writeInputError(w, r, err)
		return
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		as, err := tx.ListQualityAlerts(ctx, before, limit)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"alerts": orEmpty(as)})
		return nil
	})
}

func (h *Handler) listIncidents(w http.ResponseWriter, r *http.Request, c caller) {
	before, limit, err := h.page(r)
	if err != nil {
		h.writeInputError(w, r, err)
		return
	}
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		is, err := tx.ListIncidents(ctx, before, limit)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"incidents": orEmpty(is)})
		return nil
	})
}

func (h *Handler) usage(w http.ResponseWriter, r *http.Request, c caller) {
	month := r.URL.Query().Get("month")
	if month == "" {
		month = h.Now().In(store.Nairobi).Format("2006-01")
	}
	start, err := time.Parse("2006-01", month)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "month must look like 2026-12")
		return
	}
	end := start.AddDate(0, 1, -1)
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		days, err := tx.Usage(ctx, start, end)
		if err != nil {
			return err
		}
		totals := map[string]int64{}
		for _, d := range days {
			totals[d.Metric] += d.Count
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"month": month, "totals": totals, "days": orEmpty(days)})
		return nil
	})
}

type hostedNumber struct {
	Number     string     `json:"number"`
	WebhookURL string     `json:"webhook_url"`
	StartsAt   time.Time  `json:"starts_at"`
	EndsAt     *time.Time `json:"ends_at,omitempty"`
}

func (h *Handler) hostedNumbers(w http.ResponseWriter, r *http.Request, c caller) {
	h.inClient(w, r, c, func(ctx context.Context, tx *store.ClientTx) error {
		as, err := tx.ListHostedNumbers(ctx)
		if err != nil {
			return err
		}
		out := make([]hostedNumber, 0, len(as))
		for _, a := range as {
			n, err := h.Keys.Decrypt(a.MSISDNEnc(), store.PurposeMSISDN)
			if err != nil {
				return err
			}
			out = append(out, hostedNumber{Number: string(n), WebhookURL: a.WebhookURL, StartsAt: a.StartsAt, EndsAt: a.EndsAt})
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"numbers": out})
		return nil
	})
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// hasControlExceptNewline is hasControl for multi-line text: line breaks
// and tabs are allowed.
func hasControlExceptNewline(s string) bool {
	for _, r := range s {
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || r == 0x7f {
			return true
		}
	}
	return false
}

func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}
