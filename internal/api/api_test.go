package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/api"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/terms"
)

type env struct {
	t       *testing.T
	db      *store.DB
	keys    *secure.Keys
	h       *api.Handler
	mux     *http.ServeMux
	tokA    string
	tokB    string
	clientA string
	clientB string
}

func setup(t *testing.T) *env {
	t.Helper()
	db := storetest.New(t)
	keys, _ := secure.NewKeys(bytes.Repeat([]byte{5}, 32))
	e := &env{t: t, db: db, keys: keys}
	ctx := context.Background()
	err := db.System(ctx, func(tx *store.SystemTx) error {
		a, err := tx.CreateClient(ctx, "Client A", "pilot", "")
		if err != nil {
			return err
		}
		b, err := tx.CreateClient(ctx, "Client B", "pilot", "")
		if err != nil {
			return err
		}
		e.clientA, e.clientB = a.ID, b.ID
		if e.tokA, _, err = tx.CreateAPIKey(ctx, a.ID, "a"); err != nil {
			return err
		}
		e.tokB, _, err = tx.CreateAPIKey(ctx, b.ID, "b")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	e.h = api.New(db, keys, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), httpx.IPResolver{},
		netguard.Options{}, terms.Version, 10000)
	e.mux = http.NewServeMux()
	e.h.Routes(e.mux)
	return e
}

func (e *env) do(method, path, token string, body any) (int, map[string]any) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *env) accept(token string) {
	e.t.Helper()
	code, out := e.do("POST", "/v1/terms/accept", token, map[string]any{"version": terms.Version, "accepted_by": "Jane Ops"})
	if code != 200 {
		e.t.Fatalf("accept terms: %d %v", code, out)
	}
}

func validPlan() map[string]any {
	return map[string]any{
		"name": "Login OTP", "trigger_kind": "http",
		"trigger": map[string]any{
			"url": "https://api.client.example/otp", "body_template": `{"to":"{{phone}}"}`, "auth_header": "X-Api-Key",
		},
		"trigger_secret": "s3cr3t-value", "sender_pattern": "BANKX", "networks": []string{"safaricom", "airtel"},
		"interval_seconds": 300, "late_after_seconds": 30, "timeout_seconds": 300,
	}
}

func TestPlanIntervalWarning(t *testing.T) {
	e := setup(t)
	e.accept(e.tokA)
	// 120s interval with a 300s timeout: each SIM is busy for 300s + grace,
	// so the plan really runs about every 420s. Say so.
	p := validPlan()
	p["interval_seconds"] = 120
	code, plan := e.do("POST", "/v1/plans", e.tokA, p)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, plan)
	}
	ws, _ := plan["warnings"].([]any)
	if len(ws) != 1 || !strings.Contains(ws[0].(string), "about every 420 seconds") {
		t.Fatalf("warnings = %v", plan["warnings"])
	}
	if _, got := e.do("GET", "/v1/plans/"+plan["id"].(string), e.tokA, nil); got["warnings"] == nil {
		t.Fatal("GET lost the warning")
	}
	// Defaults (600s interval, 300s timeout) are fine.
	p = validPlan()
	delete(p, "interval_seconds")
	delete(p, "timeout_seconds")
	code, plan = e.do("POST", "/v1/plans", e.tokA, p)
	if code != http.StatusCreated || plan["warnings"] != nil || plan["interval_seconds"] != float64(600) {
		t.Fatalf("defaults: %d interval=%v warnings=%v", code, plan["interval_seconds"], plan["warnings"])
	}
}

func TestAuthentication(t *testing.T) {
	e := setup(t)
	for _, tok := range []string{"", "garbage", strings.Replace(e.tokA, e.tokA[len(e.tokA)-4:], "aaaa", 1)} {
		if code, _ := e.do("GET", "/v1/me", tok, nil); code != http.StatusUnauthorized {
			t.Errorf("token %.15q: got %d", tok, code)
		}
	}
	if code, out := e.do("GET", "/v1/me", e.tokA, nil); code != 200 || out["name"] != "Client A" || out["terms_accepted"] != false {
		t.Fatalf("me: %d %v", code, out)
	}
}

func TestTermsGateAndPlanLifecycle(t *testing.T) {
	e := setup(t)
	if code, _ := e.do("POST", "/v1/plans", e.tokA, validPlan()); code != http.StatusForbidden {
		t.Fatalf("plan created before accepting terms: %d", code)
	}
	if code, _ := e.do("POST", "/v1/terms/accept", e.tokA, map[string]any{"version": "1999-01-01", "accepted_by": "x"}); code != 400 {
		t.Fatalf("old terms version accepted: %d", code)
	}
	e.accept(e.tokA)
	code, plan := e.do("POST", "/v1/plans", e.tokA, validPlan())
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, plan)
	}
	id := plan["id"].(string)
	// The trigger secret is write-only.
	if plan["has_trigger_secret"] != true {
		t.Fatal("secret not recorded")
	}
	_, got := e.do("GET", "/v1/plans/"+id, e.tokA, nil)
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "s3cr3t-value") {
		t.Fatal("trigger secret returned by the API")
	}
	upd := validPlan()
	upd["enabled"] = false
	delete(upd, "trigger_secret") // keeps the secret
	if code, p := e.do("PUT", "/v1/plans/"+id, e.tokA, upd); code != 200 || p["enabled"] != false || p["has_trigger_secret"] != true {
		t.Fatalf("update: %d %v", code, p)
	}
	if code, _ := e.do("DELETE", "/v1/plans/"+id, e.tokA, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := e.do("GET", "/v1/plans/"+id, e.tokA, nil); code != http.StatusNotFound {
		t.Fatalf("deleted plan still found: %d", code)
	}
}

func TestPlanExpectedText(t *testing.T) {
	e := setup(t)
	e.accept(e.tokA)
	p := validPlan()
	p["expected_text"] = "  Your BANKX code is {code}.\nDo not share it.  "
	code, plan := e.do("POST", "/v1/plans", e.tokA, p)
	if code != http.StatusCreated || plan["expected_text"] != "Your BANKX code is {code}.\nDo not share it." {
		t.Fatalf("create: %d %v", code, plan)
	}
	p["expected_text"] = ""
	if code, plan = e.do("PUT", "/v1/plans/"+plan["id"].(string), e.tokA, p); code != 200 || plan["expected_text"] != nil {
		t.Fatalf("clearing the expected text: %d %v", code, plan)
	}
}

func TestReceipts(t *testing.T) {
	e := setup(t)
	now := time.Now().UTC().Format(time.RFC3339)
	one := func(r map[string]any) map[string]any { return map[string]any{"receipts": []any{r}} }
	bad := map[string]map[string]any{
		"empty":                {"receipts": []any{}},
		"no id":                one(map[string]any{"status": "delivered", "at": now}),
		"both ids":             one(map[string]any{"run_id": "00000000-0000-0000-0000-000000000001", "message_id": "m1", "status": "delivered", "at": now}),
		"interim status":       one(map[string]any{"message_id": "m1", "status": "sent", "at": now}),
		"delivered without at": one(map[string]any{"message_id": "m1", "status": "delivered"}),
		"far future":           one(map[string]any{"message_id": "m1", "status": "delivered", "at": "2099-01-01T00:00:00Z"}),
		"control chars":        one(map[string]any{"message_id": "m\x001", "status": "failed"}),
	}
	for name, body := range bad {
		if code, out := e.do("POST", "/v1/receipts", e.tokA, body); code != http.StatusBadRequest {
			t.Errorf("%s: got %d %v, want 400", name, code, out)
		}
	}
	// Receipts for tests this client does not have are reported back by position.
	code, out := e.do("POST", "/v1/receipts", e.tokA, map[string]any{"receipts": []any{
		map[string]any{"message_id": "no-such-message", "status": "DELIVRD", "at": now},
		map[string]any{"run_id": "not-a-uuid", "status": "undelivered"},
	}})
	if code != 200 || out["accepted"] != float64(0) || len(out["unknown"].([]any)) != 2 {
		t.Fatalf("unknown receipts: %d %v", code, out)
	}
}

func TestPlanValidation(t *testing.T) {
	e := setup(t)
	e.accept(e.tokA)
	mod := func(f func(p map[string]any)) map[string]any {
		p := validPlan()
		f(p)
		return p
	}
	cases := map[string]map[string]any{
		"private trigger url":    mod(func(p map[string]any) { p["trigger"].(map[string]any)["url"] = "https://169.254.169.254/" }),
		"plain http":             mod(func(p map[string]any) { p["trigger"].(map[string]any)["url"] = "http://api.client.example/" }),
		"header injection":       mod(func(p map[string]any) { p["trigger"].(map[string]any)["auth_header"] = "X\r\nEvil" }),
		"forbidden header":       mod(func(p map[string]any) { p["trigger"].(map[string]any)["auth_header"] = "Host" }),
		"no networks":            mod(func(p map[string]any) { p["networks"] = []string{} }),
		"unknown network":        mod(func(p map[string]any) { p["networks"] = []string{"vodacom"} }),
		"too frequent":           mod(func(p map[string]any) { p["interval_seconds"] = 10 }),
		"late after timeout":     mod(func(p map[string]any) { p["late_after_seconds"] = 400 }),
		"bad code pattern":       mod(func(p map[string]any) { p["code_pattern"] = "(" }),
		"self-test kind":         mod(func(p map[string]any) { p["trigger_kind"] = "probe_sms" }),
		"http without trigger":   mod(func(p map[string]any) { delete(p, "trigger") }),
		"unknown field":          mod(func(p map[string]any) { p["client_id"] = e.clientB }),
		"control chars in name":  mod(func(p map[string]any) { p["name"] = "a\x00b" }),
		"expected text too long": mod(func(p map[string]any) { p["expected_text"] = strings.Repeat("a", 501) + " {code}" }),
		"control chars in text":  mod(func(p map[string]any) { p["expected_text"] = "Code {code}\x07" }),
	}
	for name, body := range cases {
		if code, out := e.do("POST", "/v1/plans", e.tokA, body); code != http.StatusBadRequest {
			t.Errorf("%s: got %d %v, want 400", name, code, out)
		}
	}
}

// One client can never read or change another client's plans through the API.
func TestClientsAreIsolated(t *testing.T) {
	e := setup(t)
	e.accept(e.tokA)
	e.accept(e.tokB)
	_, plan := e.do("POST", "/v1/plans", e.tokA, validPlan())
	id := plan["id"].(string)

	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/plans/" + id}, {"PUT", "/v1/plans/" + id}, {"DELETE", "/v1/plans/" + id},
	} {
		var body any
		if tc.method == "PUT" {
			body = validPlan()
		}
		if code, _ := e.do(tc.method, tc.path, e.tokB, body); code != http.StatusNotFound {
			t.Errorf("client B %s on A's plan: %d, want 404", tc.method, code)
		}
	}
	_, list := e.do("GET", "/v1/plans", e.tokB, nil)
	if n := len(list["plans"].([]any)); n != 0 {
		t.Fatalf("client B sees %d plans", n)
	}
	if code, _ := e.do("GET", "/v1/runs?plan_id="+id, e.tokB, nil); code != 200 {
		t.Fatalf("runs with another client's plan id: %d", code)
	}
}

func TestWebhookSecretShownOnce(t *testing.T) {
	e := setup(t)
	code, out := e.do("PUT", "/v1/settings/webhook", e.tokA, map[string]any{"url": "https://hooks.client.example/lastmile"})
	if code != 200 || len(out["signing_secret"].(string)) < 40 {
		t.Fatalf("set webhook: %d %v", code, out)
	}
	secret := out["signing_secret"].(string)
	_, me := e.do("GET", "/v1/me", e.tokA, nil)
	raw, _ := json.Marshal(me)
	if strings.Contains(string(raw), secret) {
		t.Fatal("webhook secret returned again")
	}
	if code, _ := e.do("PUT", "/v1/settings/webhook", e.tokA, map[string]any{"url": "https://10.0.0.5/hook"}); code != 400 {
		t.Fatal("private webhook address accepted")
	}
	if code, _ := e.do("PUT", "/v1/settings/alert-email", e.tokA, map[string]any{"email": "a@b.example\r\nBcc: x@y"}); code != 400 {
		t.Fatal("header injection in email accepted")
	}
	if code, _ := e.do("PUT", "/v1/settings/alert-email", e.tokA, map[string]any{"email": "noc@client.example"}); code != 200 {
		t.Fatal("valid email rejected")
	}
}

func TestUsageAndHostedNumbers(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	err := e.db.System(ctx, func(tx *store.SystemTx) error {
		if err := tx.AddUsage(ctx, e.clientA, now, "test_runs", 7); err != nil {
			return err
		}
		_, p, err := tx.CreateProbe(ctx, "p1", "Nairobi")
		if err != nil {
			return err
		}
		sim, err := tx.AddSIM(ctx, e.keys, store.NewSIM{ProbeID: p.ID, Slot: 0, Network: "safaricom",
			MSISDN: "+254711222333", Role: "hosting", Owner: "company"})
		if err != nil {
			return err
		}
		_, _, err = tx.CreateAllocation(ctx, e.keys, e.clientA, sim.ID, "https://platform.example/hook", now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, u := e.do("GET", "/v1/usage", e.tokA, nil)
	if u["totals"].(map[string]any)["test_runs"].(float64) != 7 {
		t.Fatalf("usage: %v", u)
	}
	_, nums := e.do("GET", "/v1/hosting/numbers", e.tokA, nil)
	if list := nums["numbers"].([]any); len(list) != 1 || list[0].(map[string]any)["number"] != "+254711222333" {
		t.Fatalf("hosted numbers: %v", nums)
	}
	_, nb := e.do("GET", "/v1/hosting/numbers", e.tokB, nil)
	if len(nb["numbers"].([]any)) != 0 {
		t.Fatal("client B sees client A's hosted numbers")
	}
	_, ub := e.do("GET", "/v1/usage", e.tokB, nil)
	if len(ub["totals"].(map[string]any)) != 0 {
		t.Fatal("client B sees client A's usage")
	}
}
