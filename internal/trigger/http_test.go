package trigger

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
)

func TestValidate(t *testing.T) {
	prod := netguard.Options{}
	bad := []HTTPConfig{
		{URL: "http://example.com"},
		{URL: "https://example.com", Method: "DELETE"},
		{URL: "https://example.com", Method: "GET", BodyTemplate: "x"},
		{URL: "https://example.com", AuthHeader: "Host"},
		{URL: "https://example.com", AuthHeader: "X-Key\r\nEvil: 1"},
		{URL: "https://example.com", ContentType: "text/plain\r\nX: y"},
		{URL: "https://169.254.169.254/"},
	}
	for i, c := range bad {
		if err := c.Validate(prod); err == nil {
			t.Errorf("case %d should fail: %+v", i, c)
		}
	}
	good := HTTPConfig{URL: "https://api.example.com/otp", AuthHeader: "X-Api-Key"}
	if err := good.Validate(prod); err != nil {
		t.Fatal(err)
	}
	if good.Method != http.MethodPost || good.ContentType != "application/json" {
		t.Fatalf("defaults not applied: %+v", good)
	}
}

func TestRenderEscapesJSON(t *testing.T) {
	got := render(`{"phone":"{{phone}}"}`, "application/json", `x","admin":true,"y":"`, "r1")
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("rendered body is not valid JSON: %v", err)
	}
	if _, injected := m["admin"]; injected || len(m) != 1 {
		t.Fatalf("value escaped its string: %s", got)
	}
}

func TestHTTPTrigger(t *testing.T) {
	var gotBody, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotKey = string(b), r.Header.Get("X-Api-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message_id":"gw-123"}`))
	}))
	defer srv.Close()

	opts := netguard.Options{AllowPrivate: true}
	cfg := HTTPConfig{
		URL:            srv.URL,
		BodyTemplate:   `{"msisdn":"{{phone}}","ref":"{{run_id}}"}`,
		AuthHeader:     "X-Api-Key",
		MessageIDField: "message_id",
	}
	if err := cfg.Validate(opts); err != nil {
		t.Fatal(err)
	}
	res, err := HTTP(context.Background(), netguard.NewClient(opts), opts, cfg, "k-1", "+254700000001", "run-9")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK() || res.GatewayMessageID != "gw-123" {
		t.Fatalf("unexpected result %+v", res)
	}
	if gotBody != `{"msisdn":"+254700000001","ref":"run-9"}` || gotKey != "k-1" {
		t.Fatalf("request not as configured: %s %s", gotBody, gotKey)
	}
}

func TestHTTPTriggerBlockedInProduction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	cfg := HTTPConfig{URL: srv.URL, Method: http.MethodPost}
	_, err := HTTP(context.Background(), netguard.NewClient(netguard.Options{}), netguard.Options{}, cfg, "", "+254700000001", "r")
	if err == nil {
		t.Fatal("local target reached with production settings")
	}
}

func TestRenderFormAndURL(t *testing.T) {
	got := render("msisdn={{phone}}&ref={{run_id}}", "application/x-www-form-urlencoded", "+254700000001", "r 1")
	if got != "msisdn=%2B254700000001&ref=r+1" {
		t.Fatalf("form body: %s", got)
	}
	if got := renderURL("https://x.example/otp?to={{phone}}", "+254700000001", "r"); got != "https://x.example/otp?to=%2B254700000001" {
		t.Fatalf("url: %s", got)
	}
	// A phone value cannot change the host.
	c := HTTPConfig{URL: "https://{{phone}}/otp"}
	if err := c.Validate(netguard.Options{}); err == nil {
		t.Fatal("placeholder in host accepted")
	}
}

func TestLargeNumericMessageID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id": 12345678901234567890}`))
	}))
	defer srv.Close()
	opts := netguard.Options{AllowPrivate: true}
	cfg := HTTPConfig{URL: srv.URL, MessageIDField: "id"}
	_ = cfg.Validate(opts)
	res, err := HTTP(context.Background(), netguard.NewClient(opts), opts, cfg, "", "+254700000001", "r")
	if err != nil || res.GatewayMessageID != "12345678901234567890" {
		t.Fatalf("got %q %v", res.GatewayMessageID, err)
	}
}

// A message ID is stored as text: a cut must not split a character, and
// characters Postgres refuses must go. Otherwise recording the result
// fails and the client is sent the same test again.
func TestMessageIDIsAlwaysStorable(t *testing.T) {
	for in, want := range map[string]string{
		strings.Repeat("a", 199) + "é": strings.Repeat("a", 199),
		"gw\x00-1\n":                   "gw-1",
		"gw-1":                         "gw-1",
	} {
		if got := cleanID(in); got != want {
			t.Errorf("cleanID(%q) = %q, want %q", in, got, want)
		}
	}
}
