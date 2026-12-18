// Command probe-sim acts as a probe phone, for demos and local testing
// without a real phone. It sends a heartbeat and then SMS events, exactly
// as the Termux script does.
//
//	probe-sim -server http://127.0.0.1:8080 -sender MPESA -body "Your code is 123456" -slot 0
//
// The probe token is read from LASTMILE_PROBE_TOKEN, never from a flag, so
// it does not appear in the process list or shell history.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	server := flag.String("server", "http://127.0.0.1:8080", "server base URL")
	sender := flag.String("sender", "MPESA", "SMS sender")
	body := flag.String("body", "Your code is 123456", "SMS text")
	slot := flag.Int("slot", -1, "SIM slot (omit for single-SIM phones)")
	count := flag.Int("count", 1, "number of SMS to send")
	delay := flag.Duration("delay", 0, "simulated delivery delay added to received_at")
	flag.Parse()
	if *count < 1 || *count > 100 {
		return errors.New("-count must be 1 to 100")
	}

	token := os.Getenv("LASTMILE_PROBE_TOKEN")
	if token == "" {
		return errors.New("set LASTMILE_PROBE_TOKEN")
	}
	c := &http.Client{Timeout: 15 * time.Second}
	post := func(path string, v any) (map[string]any, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, *server+path, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s: HTTP %d: %s", path, resp.StatusCode, raw)
		}
		var out map[string]any
		return out, json.Unmarshal(raw, &out)
	}

	hb, err := post("/v1/probe/heartbeat", map[string]any{
		"phone_time": time.Now().UTC(), "app_version": "probe-sim", "battery_pct": 100, "charging": true, "signal_dbm": -80,
	})
	if err != nil {
		return err
	}
	fmt.Printf("heartbeat ok, clock offset %v ms\n", hb["clock_offset_ms"])

	events := make([]map[string]any, 0, *count)
	for i := 0; i < *count; i++ {
		id := make([]byte, 12)
		_, _ = rand.Read(id)
		e := map[string]any{
			"event_id":    "sim-" + hex.EncodeToString(id),
			"type":        "sms_received",
			"sender":      *sender,
			"body":        *body,
			"received_at": time.Now().Add(*delay).UTC(),
		}
		if *slot >= 0 {
			e["slot"] = *slot
		}
		events = append(events, e)
	}
	out, err := post("/v1/probe/events", map[string]any{"events": events})
	if err != nil {
		return err
	}
	accepted, _ := out["accepted"].([]any)
	rejected, _ := out["rejected"].([]any)
	fmt.Printf("events: %d accepted, %d rejected\n", len(accepted), len(rejected))
	for _, r := range rejected {
		fmt.Printf("  rejected: %v\n", r)
	}
	return nil
}
