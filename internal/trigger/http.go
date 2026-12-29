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
	"mime"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"unicode"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
)

// HTTPConfig is a plan's trigger_config for trigger_kind "http".
type HTTPConfig struct {
	// URL may contain {{phone}} and {{run_id}} (URL-escaped when filled in).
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
	if len(c.URL) > 2048 {
		return errors.New("url too long")
	}
	// Validate the URL as it will be after filling in placeholders.
	if _, err := netguard.ValidateURL(renderURL(c.URL, "+254700000000", "00000000-0000-0000-0000-000000000000"), opts); err != nil {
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
	if len(c.ContentType) > 100 {
		return errors.New("content_type is not valid")
	}
	if _, _, err := mime.ParseMediaType(c.ContentType); err != nil {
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

// render fills a body template, escaping values for the body's format so a
// value can never break out of its place: JSON-escaped in JSON bodies,
// URL-escaped in form bodies (so "+254..." does not turn into a space).
func render(tmpl, contentType, phone, runID string) string {
	esc := func(s string) string { return s }
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		esc = func(s string) string {
			b, _ := json.Marshal(s)
			return string(b[1 : len(b)-1])
		}
	case mediaType == "application/x-www-form-urlencoded":
		esc = url.QueryEscape
	}
	return strings.NewReplacer("{{phone}}", esc(phone), "{{run_id}}", esc(runID)).Replace(tmpl)
}

// renderURL fills placeholders in the URL, URL-escaped.
func renderURL(raw, phone, runID string) string {
	return strings.NewReplacer("{{phone}}", url.QueryEscape(phone), "{{run_id}}", url.QueryEscape(runID)).Replace(raw)
}

// HTTP fires the trigger. The client must come from netguard.NewClient.
func HTTP(ctx context.Context, client *http.Client, opts netguard.Options, cfg HTTPConfig, secret, phone, runID string) (Result, error) {
	var body io.Reader
	if cfg.BodyTemplate != "" {
		body = strings.NewReader(render(cfg.BodyTemplate, cfg.ContentType, phone, runID))
	}
	req, err := http.NewRequestWithContext(ctx, cfg.Method, renderURL(cfg.URL, phone, runID), body)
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
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // keep large numeric IDs exact
		if dec.Decode(&m) == nil {
			switch v := m[cfg.MessageIDField].(type) {
			case string:
				res.GatewayMessageID = cleanID(v)
			case json.Number:
				res.GatewayMessageID = cleanID(v.String())
			}
		}
	}
	return res, nil
}

// cleanID makes a client's message ID safe to store: at most 200 bytes, cut
// between characters, without control characters or broken text (which
// Postgres refuses).
func cleanID(s string) string {
	if len(s) > 200 {
		s = s[:200]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}
