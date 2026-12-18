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
	"time"
	"unicode/utf8"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/sms"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Limits on what a phone may send.
const (
	MaxEventsPerBatch = 100
	MaxBodyLength     = 2000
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
	Limiter  *httpx.Limiter // per probe
	AuthFail *httpx.Limiter // per IP, for failed authentication
	IPs      httpx.IPResolver
	OnSMS    []OnSMS
	Now      func() time.Time

	events     *metrics.Counter
	heartbeats *metrics.Counter
}

// New builds the handler and registers its metrics.
func New(db *store.DB, keys *secure.Keys, log *slog.Logger, reg *metrics.Registry, ips httpx.IPResolver, perMinute int) *Handler {
	return &Handler{
		DB:         db,
		Keys:       keys,
		Log:        log,
		Limiter:    httpx.NewLimiter(perMinute),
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
}

type probeHandler func(w http.ResponseWriter, r *http.Request, probeID string)

// auth checks the probe token and applies rate limits.
func (h *Handler) auth(next probeHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := httpx.IPKey(h.IPs.ClientIP(r))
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
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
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
	case req.SignalDBM != nil && (*req.SignalDBM < -200 || *req.SignalDBM > 0):
		httpx.WriteError(w, http.StatusBadRequest, "signal_dbm must be between -200 and 0")
		return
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
	if err != nil {
		httpx.Internal(w, r, h.Log, err)
		return
	}
	h.heartbeats.Inc()
	httpx.WriteJSON(w, http.StatusOK, heartbeatResponse{ServerTime: now.UTC(), ClockOffsetMS: offset})
}

// Events -----------------------------------------------------------------

type event struct {
	EventID    string     `json:"event_id"`
	Type       string     `json:"type"`
	Slot       *int       `json:"slot"`
	Sender     string     `json:"sender"`
	Body       string     `json:"body"`
	ReceivedAt time.Time  `json:"received_at"`
	SMSCAt     *time.Time `json:"smsc_at"`
	Parts      int        `json:"parts"`
}

type eventsRequest struct {
	Events []event `json:"events"`
}

type rejected struct {
	EventID string `json:"event_id"`
	Reason  string `json:"reason"`
}

// eventsResponse tells the phone which events it can delete from its
// buffer: accepted ones (new or already stored) and rejected ones (which
// would never be accepted, so retrying is pointless).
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

func (h *Handler) validate(e event, now time.Time, offset time.Duration) string {
	switch {
	case !validEventID(e.EventID):
		return "event_id must be 8 to 128 letters, digits, '-', '_' or '.'"
	case e.Type != "sms_received":
		return "unknown event type"
	case e.Slot != nil && (*e.Slot < 0 || *e.Slot > 3):
		return "slot must be 0 to 3"
	case e.Sender == "" || len(e.Sender) > 64:
		return "sender must be 1 to 64 characters"
	case len(e.Body) > MaxBodyLength || !utf8.ValidString(e.Body):
		return "body must be valid text of at most 2000 bytes"
	case e.ReceivedAt.IsZero():
		return "received_at is required"
	case absDuration(now.Sub(e.ReceivedAt.Add(offset))) > maxClockSkew:
		return "received_at is too far from server time"
	case e.Parts < 0 || e.Parts > 20:
		return "parts must be 0 to 20"
	}
	return ""
}

func (h *Handler) ingestEvents(w http.ResponseWriter, r *http.Request, probeID string) {
	var req eventsRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Events) == 0 || len(req.Events) > MaxEventsPerBatch {
		httpx.WriteError(w, http.StatusBadRequest, "send 1 to 100 events per batch")
		return
	}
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
			if reason := h.validate(e, now, offset); reason != "" {
				resp.Rejected = append(resp.Rejected, rejected{EventID: e.EventID, Reason: reason})
				h.events.Inc("rejected")
				continue
			}
			m := store.IncomingSMS{
				EventID:    e.EventID,
				Slot:       e.Slot,
				Sender:     sms.NormalizeSender(e.Sender),
				Body:       e.Body,
				ReceivedAt: e.ReceivedAt,
				SMSCAt:     e.SMSCAt,
				Parts:      e.Parts,
				BodyHash:   h.Keys.LookupHash(e.Body),
			}
			res, err := tx.IngestSMS(ctx, probeID, offsetMS, m)
			if err != nil {
				return err
			}
			resp.Accepted = append(resp.Accepted, e.EventID)
			switch {
			case !res.New:
				h.events.Inc("repeat")
				continue
			case res.Duplicate:
				h.events.Inc("duplicate")
			case !res.Attributed:
				h.events.Inc("unattributed")
			default:
				h.events.Inc("stored")
			}
			for _, hook := range h.OnSMS {
				if err := hook(ctx, tx, res, m); err != nil {
					return err
				}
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

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
