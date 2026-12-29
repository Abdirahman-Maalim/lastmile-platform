// Package ingest is the API the probe phones call: heartbeats with their
// health and clock, and batches of received SMS. Every request carries the
// probe's own token. Events carry IDs made on the phone, so a phone can
// resend a batch after a network failure without creating duplicates.
package ingest

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/engine"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/sms"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Limits on what a phone may send.
const (
	MaxEventsPerBatch = 100
	MaxBodyLength     = 2000 // characters, as stored
	maxBodyBytes      = 8000
	// Phone times further than this from the server (after clock offset)
	// are rejected as bogus.
	maxClockSkew = 48 * time.Hour
)

// OnSMS is called after each newly stored SMS, inside the same transaction.
// Number hosting uses it to queue forwarding.
type OnSMS func(ctx context.Context, tx *store.SystemTx, r store.IngestResult, m store.IncomingSMS) error

// Handler serves the probe API.
type Handler struct {
	DB       *store.DB
	Keys     *secure.Keys
	Log      *slog.Logger
	Limiter  *httpx.Limiter // requests per probe
	Events   *httpx.Limiter // SMS events per probe, so a stolen token cannot flood storage
	AuthFail *httpx.Limiter // per IP, for failed authentication
	IPs      httpx.IPResolver
	OnSMS    []OnSMS
	Now      func() time.Time

	events     *metrics.Counter
	heartbeats *metrics.Counter
}

// New builds the handler and registers its metrics. perMinute limits
// requests and eventsPerMinute limits SMS events, per probe.
func New(db *store.DB, keys *secure.Keys, log *slog.Logger, reg *metrics.Registry, ips httpx.IPResolver, perMinute, eventsPerMinute int) *Handler {
	return &Handler{
		DB:         db,
		Keys:       keys,
		Log:        log,
		Limiter:    httpx.NewLimiter(perMinute),
		Events:     httpx.NewLimiterBurst(eventsPerMinute, max(eventsPerMinute/2, MaxEventsPerBatch)),
		AuthFail:   httpx.NewLimiter(20),
		IPs:        ips,
		Now:        time.Now,
		events:     reg.NewCounter("lastmile_probe_events_total", "SMS events received from probes, by result.", "result"),
		heartbeats: reg.NewCounter("lastmile_probe_heartbeats_total", "Heartbeats received from probes."),
	}
}

// Routes registers the probe endpoints.
func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("POST /v1/probe/heartbeat", h.auth(h.heartbeat))
	mux.Handle("POST /v1/probe/events", h.auth(h.ingestEvents))
	mux.Handle("GET /v1/probe/tasks", h.auth(h.tasks))
}

type probeHandler func(w http.ResponseWriter, r *http.Request, probeID string)

// auth checks the probe token and applies rate limits.
func (h *Handler) auth(next probeHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := httpx.IPKey(h.IPs.ClientIP(r))
		// Refuse an IP that keeps failing before doing a database lookup.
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
		var probeID string
		err := h.DB.System(r.Context(), func(tx *store.SystemTx) error {
			var err error
			probeID, err = tx.AuthenticateProbe(r.Context(), token)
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
		if !h.Limiter.Allow(probeID) {
			w.Header().Set("Retry-After", "10")
			httpx.WriteError(w, http.StatusTooManyRequests, "rate limit exceeded")
			return
		}
		next(w, r, probeID)
	})
}

func (h *Handler) authFailed(w http.ResponseWriter, ip string) {
	if !h.AuthFail.Allow(ip) {
		w.Header().Set("Retry-After", "60")
		httpx.WriteError(w, http.StatusTooManyRequests, "too many failed attempts")
		return
	}
	httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
}

// Heartbeat --------------------------------------------------------------

type heartbeatRequest struct {
	PhoneTime  time.Time `json:"phone_time"`
	AppVersion string    `json:"app_version"`
	BatteryPct *int      `json:"battery_pct"`
	Charging   *bool     `json:"charging"`
	SignalDBM  *int      `json:"signal_dbm"`
}

type heartbeatResponse struct {
	ServerTime    time.Time `json:"server_time"`
	ClockOffsetMS int64     `json:"clock_offset_ms"`
}

func (h *Handler) heartbeat(w http.ResponseWriter, r *http.Request, probeID string) {
	var req heartbeatRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid JSON request")
		return
	}
	now := h.Now()
	switch {
	case req.PhoneTime.IsZero():
		httpx.WriteError(w, http.StatusBadRequest, "phone_time is required")
		return
	case absDuration(now.Sub(req.PhoneTime)) > maxClockSkew:
		httpx.WriteError(w, http.StatusBadRequest, "phone_time is too far from server time; check the phone clock")
		return
	case len(req.AppVersion) > 50:
		httpx.WriteError(w, http.StatusBadRequest, "app_version too long")
		return
	case req.BatteryPct != nil && (*req.BatteryPct < 0 || *req.BatteryPct > 100):
		httpx.WriteError(w, http.StatusBadRequest, "battery_pct must be 0 to 100")
		return
	}
	// Android gives 2147483647 when it does not know the signal. Drop such a
	// reading, not the heartbeat: without one the phone counts as dead.
	if req.SignalDBM != nil && (*req.SignalDBM < -200 || *req.SignalDBM > 0) {
		req.SignalDBM = nil
	}
	var offset int64
	err := h.DB.System(r.Context(), func(tx *store.SystemTx) error {
		var err error
		offset, err = tx.RecordHeartbeat(r.Context(), probeID, store.Heartbeat{
			PhoneTime: req.PhoneTime, AppVersion: req.AppVersion,
			BatteryPct: req.BatteryPct, Charging: req.Charging, SignalDBM: req.SignalDBM,
		}, now)
		return err
	})
	if errors.Is(err, store.ErrNotFound) { // revoked since authentication
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if err != nil {
		httpx.Internal(w, r, h.Log, err)
		return
	}
	h.heartbeats.Inc()
	httpx.WriteJSON(w, http.StatusOK, heartbeatResponse{ServerTime: now.UTC(), ClockOffsetMS: offset})
}

// Events -----------------------------------------------------------------

// event is one item in a batch. Type "sms_received" reports an incoming
// SMS; type "sms_sent" reports the result of a self-test task.
type event struct {
	EventID string `json:"event_id"`
	Type    string `json:"type"`

	// sms_received
	Slot       *int       `json:"slot"`
	Sender     string     `json:"sender"`
	Body       string     `json:"body"`
	ReceivedAt time.Time  `json:"received_at"`
	SMSCAt     *time.Time `json:"smsc_at"`
	Parts      int        `json:"parts"`

	// sms_sent
	RunID  string    `json:"run_id"`
	SentAt time.Time `json:"sent_at"`
	OK     *bool     `json:"ok"`
	Error  string    `json:"error"`
}

type eventsRequest struct {
	Events []event `json:"events"`
}

// rejected explains why an event was not stored. Retryable rejections may
// succeed later (for example after the phone's clock is fixed), so the
// phone keeps them; permanent ones never will, so the phone deletes them.
type rejected struct {
	EventID   string `json:"event_id"`
	Reason    string `json:"reason"`
	Retryable bool   `json:"retryable"`
}

// eventsResponse tells the phone which events it can delete from its
// buffer: accepted ones (new or already stored) and permanently rejected
// ones.
type eventsResponse struct {
	Accepted []string   `json:"accepted"`
	Rejected []rejected `json:"rejected"`
}

func validEventID(s string) bool {
	if len(s) < 8 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		ok := r == '-' || r == '_' || r == '.' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return false
		}
	}
	return true
}

// validate checks one event. It returns a reason and whether retrying could
// help; an empty reason means the event is valid. The sender must already
// be normalised into e.Sender.
func (h *Handler) validate(e event, now time.Time, offset time.Duration) (string, bool) {
	if !validEventID(e.EventID) {
		return "event_id must be 8 to 128 letters, digits, '-', '_' or '.'", false
	}
	switch e.Type {
	case "sms_received":
	case "sms_sent":
		switch {
		case !store.ValidID(e.RunID):
			return "run_id is not valid", false
		case e.OK == nil:
			return "ok is required", false
		case len(e.Error) > 500 || hasControl(e.Error, false):
			return "error must be at most 500 printable characters", false
		case e.SentAt.IsZero():
			return "sent_at is required", false
		case absDuration(now.Sub(e.SentAt.Add(offset))) > maxClockSkew:
			return "sent_at is too far from server time; check the phone clock", true
		}
		return "", false
	default:
		return "unknown event type", false
	}
	switch {
	case e.Slot != nil && (*e.Slot < 0 || *e.Slot > 3):
		return "slot must be 0 to 3", false
	case e.Sender == "" || len(e.Sender) > 64 || hasControl(e.Sender, false):
		return "sender must be 1 to 64 printable characters", false
	case !utf8.ValidString(e.Body) || hasControl(e.Body, true):
		return "body must be valid text without control characters", false
	case len(e.Body) > maxBodyBytes || utf8.RuneCountInString(e.Body) > MaxBodyLength:
		return "body must be at most 2000 characters", false
	case e.Parts < 0 || e.Parts > 20:
		return "parts must be 0 to 20", false
	case e.ReceivedAt.IsZero():
		return "received_at is required", false
	case absDuration(now.Sub(e.ReceivedAt.Add(offset))) > maxClockSkew:
		return "received_at is too far from server time; check the phone clock", true
	case e.SMSCAt != nil && absDuration(now.Sub(*e.SMSCAt)) > maxClockSkew:
		return "smsc_at is too far from server time", true
	}
	return "", false
}

// hasControl reports control characters. Newlines and tabs are allowed in
// message bodies; NUL and the rest never are (Postgres rejects NUL).
func hasControl(s string, body bool) bool {
	for _, r := range s {
		if body && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func (h *Handler) ingestEvents(w http.ResponseWriter, r *http.Request, probeID string) {
	var req eventsRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid JSON request")
		return
	}
	if len(req.Events) == 0 || len(req.Events) > MaxEventsPerBatch {
		httpx.WriteError(w, http.StatusBadRequest, "send 1 to 100 events per batch")
		return
	}
	if !h.Events.AllowN(probeID, len(req.Events)) {
		h.events.Add(float64(len(req.Events)), "over_budget")
		w.Header().Set("Retry-After", "60")
		httpx.WriteError(w, http.StatusTooManyRequests, "event budget exceeded; keep the events and retry later")
		return
	}
	// A fixed order, SIM slot first, means every batch takes the per-SIM
	// ingest locks in the same order (no deadlocks between overlapping
	// uploads), and stores the earliest copy of a duplicate first.
	slotOf := func(p *int) int {
		if p == nil {
			return -1
		}
		return *p
	}
	sort.SliceStable(req.Events, func(i, j int) bool {
		a, b := req.Events[i], req.Events[j]
		if sa, sb := slotOf(a.Slot), slotOf(b.Slot); sa != sb {
			return sa < sb
		}
		if !a.ReceivedAt.Equal(b.ReceivedAt) {
			return a.ReceivedAt.Before(b.ReceivedAt)
		}
		return a.EventID < b.EventID
	})

	resp := eventsResponse{Accepted: []string{}, Rejected: []rejected{}}
	now := h.Now()
	ctx := r.Context()

	err := h.DB.System(ctx, func(tx *store.SystemTx) error {
		probe, err := tx.GetProbe(ctx, probeID)
		if err != nil {
			return err
		}
		var offsetMS int64
		if probe.ClockOffsetMS != nil {
			offsetMS = *probe.ClockOffsetMS
		}
		offset := time.Duration(offsetMS) * time.Millisecond

		for _, e := range req.Events {
			e.Sender = sms.NormalizeSender(e.Sender)
			if reason, retry := h.validate(e, now, offset); reason != "" {
				resp.Rejected = append(resp.Rejected, rejected{EventID: e.EventID, Reason: reason, Retryable: retry})
				h.events.Inc("rejected")
				continue
			}
			if e.Type == "sms_sent" {
				// Reporting the same result twice, or a run this probe does
				// not own, changes nothing; either way the phone can drop it.
				err := tx.ProbeReportedSend(ctx, probeID, e.RunID, e.SentAt.Add(offset), *e.OK, e.Error)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				resp.Accepted = append(resp.Accepted, e.EventID)
				h.events.Inc("send_report")
				continue
			}
			m := store.IncomingSMS{
				EventID:    e.EventID,
				Slot:       e.Slot,
				Sender:     e.Sender,
				Body:       e.Body,
				ReceivedAt: e.ReceivedAt,
				SMSCAt:     e.SMSCAt,
				Parts:      e.Parts,
				BodyHash:   h.Keys.LookupHash(e.Body),
			}
			// Each event gets a savepoint, so one failing event is reported
			// back on its own instead of failing the whole batch.
			if err := tx.Savepoint(ctx); err != nil {
				return err
			}
			res, err := h.storeOne(ctx, tx, probeID, offsetMS, m)
			if err != nil {
				if rbErr := tx.RollbackTo(ctx); rbErr != nil {
					return rbErr
				}
				h.Log.ErrorContext(ctx, "storing probe event failed", "probe", probeID, "err", err)
				resp.Rejected = append(resp.Rejected, rejected{EventID: e.EventID, Reason: "temporary server error", Retryable: true})
				h.events.Inc("error")
				continue
			}
			if err := tx.ReleaseSavepoint(ctx); err != nil {
				return err
			}
			resp.Accepted = append(resp.Accepted, e.EventID)
			switch {
			case !res.New:
				h.events.Inc("repeat")
			case res.Duplicate:
				h.events.Inc("duplicate")
			case !res.Attributed:
				h.events.Inc("unattributed")
			default:
				h.events.Inc("stored")
			}
		}
		return nil
	})
	if err != nil {
		httpx.Internal(w, r, h.Log, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// storeOne stores an event and, if it is new, runs the hooks.
func (h *Handler) storeOne(ctx context.Context, tx *store.SystemTx, probeID string, offsetMS int64, m store.IncomingSMS) (store.IngestResult, error) {
	res, err := tx.IngestSMS(ctx, probeID, offsetMS, m)
	if err != nil || !res.New {
		return res, err
	}
	for _, hook := range h.OnSMS {
		if err := hook(ctx, tx, res, m); err != nil {
			return res, err
		}
	}
	return res, nil
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Tasks ------------------------------------------------------------------

type task struct {
	RunID string `json:"run_id"`
	Slot  int    `json:"slot"`
	To    string `json:"to"`
	Body  string `json:"body"`
}

// tasks hands the phone the self-test SMS it should send now. Each task is
// given out once; the phone reports the result as an sms_sent event.
func (h *Handler) tasks(w http.ResponseWriter, r *http.Request, probeID string) {
	ctx := r.Context()
	out := struct {
		Tasks []task `json:"tasks"`
	}{Tasks: []task{}}
	err := h.DB.System(ctx, func(tx *store.SystemTx) error {
		claimed, err := tx.ClaimProbeTasks(ctx, probeID, h.Now(), 2*time.Minute, 10)
		if err != nil {
			return err
		}
		for _, t := range claimed {
			to, err := h.Keys.Decrypt(t.TargetMSISDNEnc, store.PurposeMSISDN)
			if err != nil {
				return err
			}
			out.Tasks = append(out.Tasks, task{RunID: t.RunID, Slot: t.FromSlot, To: string(to), Body: engine.SelfTestBody(t.RunID)})
		}
		return nil
	})
	if err != nil {
		httpx.Internal(w, r, h.Log, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
