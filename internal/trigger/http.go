// Package trigger starts test runs. The HTTP trigger calls a client's own
// endpoint (for example their "send OTP" API) with one of our numbers, so
// the client's real system sends the SMS we then wait for.
package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"strings"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
)

// HTTPConfig is a plan's trigger_config for trigger_kind "http".
type HTTPConfig struct {
	URL    string `json:"url"`
	Method string `json:"method,omitempty"` // POST (default) or GET
	// BodyTemplate may contain {{phone}} and {{run_id}}.
	BodyTemplate string `json:"body_template,omitempty"`
	ContentType  string `json:"content_type,omitempty"`
	// AuthHeader names the header that carries the plan's secret, such as
	// "Authorization" or "X-Api-Key". The secret itself is stored encrypted,
	// never in this config.
	AuthHeader string `json:"auth_header,omitempty"`
	// MessageIDField is a top-level JSON field in the response holding the
	// client's gateway message ID, if they return one.
	MessageIDField string `json:"message_id_field,omitempty"`
}

const maxTemplate = 4096

// forbiddenHeaders cannot be set through AuthHeader.
var forbiddenHeaders = map[string]bool{
	"Host": true, "Content-Length": true, "Content-Type": true, "Transfer-Encoding": true,
	"Connection": true, "Cookie": true, "Te": true, "Upgrade": true, "Proxy-Authorization": true,
}

// Validate checks a config before it is stored.
func (c *HTTPConfig) Validate(opts netguard.Options) error {
	if _, err := netguard.ValidateURL(c.URL, opts); err != nil {
		return err
	}
	switch c.Method {
	case "":
		c.Method = http.MethodPost
	case http.MethodPost, http.MethodGet:
	default:
		return errors.New("method must be POST or GET")
	}
	if len(c.BodyTemplate) > maxTemplate {
		return errors.New("body_template too long")
	}
	if c.Method == http.MethodGet && c.BodyTemplate != "" {
		return errors.New("GET requests cannot have a body_template")
	}
	if c.ContentType == "" {
		c.ContentType = "application/json"
	}
	if len(c.ContentType) > 100 || strings.ContainsAny(c.ContentType, "\r\n") {
		return errors.New("content_type is not valid")
	}
	if c.AuthHeader != "" {
		if !validHeaderName(c.AuthHeader) {
			return errors.New("auth_header is not a valid header name")
		}
		if forbiddenHeaders[textproto.CanonicalMIMEHeaderKey(c.AuthHeader)] {
			return fmt.Errorf("auth_header cannot be %s", c.AuthHeader)
		}
	}
	if len(c.MessageIDField) > 100 {
		return errors.New("message_id_field too long")
	}
	return nil
}

func validHeaderName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		ok := r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return false
		}
	}
	return true
}

// Result is what happened when the trigger ran.
type Result struct {
	Status           int    // HTTP status, 0 if no response
	GatewayMessageID string // from the response, if configured and present
}

// OK reports whether the client's endpoint accepted the request.
func (r Result) OK() bool { return r.Status >= 200 && r.Status < 300 }

// render fills the template. In JSON bodies the values are JSON-escaped, so
// a value can never break out of its string.
func render(tmpl, contentType, phone, runID string) string {
	esc := func(s string) string { return s }
	if strings.HasPrefix(contentType, "application/json") {
		esc = func(s string) string {
			b, _ := json.Marshal(s)
			return string(b[1 : len(b)-1])
		}
	}
	return strings.NewReplacer("{{phone}}", esc(phone), "{{run_id}}", esc(runID)).Replace(tmpl)
}

// HTTP fires the trigger. The client must come from netguard.NewClient.
func HTTP(ctx context.Context, client *http.Client, opts netguard.Options, cfg HTTPConfig, secret, phone, runID string) (Result, error) {
	var body io.Reader
	if cfg.BodyTemplate != "" {
		body = strings.NewReader(render(cfg.BodyTemplate, cfg.ContentType, phone, runID))
	}
	req, err := http.NewRequestWithContext(ctx, cfg.Method, cfg.URL, body)
	if err != nil {
		return Result{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", cfg.ContentType)
	}
	req.Header.Set("User-Agent", "lastmile-probe/1")
	if cfg.AuthHeader != "" && secret != "" {
		req.Header.Set(cfg.AuthHeader, secret)
	}
	resp, err := netguard.Do(ctx, client, req, opts)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	res := Result{Status: resp.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if cfg.MessageIDField != "" && res.OK() {
		var m map[string]any
		if json.NewDecoder(bytes.NewReader(raw)).Decode(&m) == nil {
			switch v := m[cfg.MessageIDField].(type) {
			case string:
				res.GatewayMessageID = truncate(v, 200)
			case float64:
				res.GatewayMessageID = truncate(fmt.Sprintf("%.0f", v), 200)
			}
		}
	}
	return res, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
