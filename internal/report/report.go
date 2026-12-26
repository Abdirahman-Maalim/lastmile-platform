// Package report builds a client's monthly delivery report from the daily
// summaries: delivery rates and delays per plan and network, and every
// incident in the month. It renders as plain text or as a self-contained
// HTML page that can be emailed or printed to PDF.
package report

import (
	"context"
	"fmt"
	"html/template"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Report is one client's month.
type Report struct {
	ClientName  string
	Month       string // "December 2026"
	GeneratedAt time.Time
	Rows        []Row
	Incidents   []Incident
}

// Row summarises one plan on one network for the month.
type Row struct {
	Plan, Network                    string
	Tests                            int
	Delivered, Late, Missing, Failed int
	MedianDailyP50MS                 *int64 // the median of the days' median delays (arrived messages only)
	WorstDailyP95MS                  *int64 // the slowest day's 95th percentile
	// Arrived messages whose sender ID or text differed from what the plan
	// expects (counted only for plans that give a sender or an expected text).
	SenderChanged, TextChanged int
	// Delivery receipts the client forwarded, and those the phone contradicted.
	Receipts, FalseDelivery, EarlyReceipt, FalseFailure int
}

// ReceiptRows returns the rows for which the client forwarded receipts.
func (r Report) ReceiptRows() []Row {
	var out []Row
	for _, row := range r.Rows {
		if row.Receipts > 0 {
			out = append(out, row)
		}
	}
	return out
}

// ContentChanges returns the rows where a sender ID or text was changed.
func (r Report) ContentChanges() []Row {
	var out []Row
	for _, row := range r.Rows {
		if row.SenderChanged > 0 || row.TextChanged > 0 {
			out = append(out, row)
		}
	}
	return out
}

// Rate returns part as a percentage of the row's tests.
func (r Row) Rate(part int) string {
	if r.Tests == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(part)/float64(r.Tests))
}

// Incident is one incident as shown in the report.
type Incident struct {
	Plan, Network, Cause string
	Started              time.Time
	Ended                *time.Time
}

// Duration is how long the incident lasted, or "ongoing".
func (i Incident) Duration() string {
	if i.Ended == nil {
		return "ongoing"
	}
	return i.Ended.Sub(i.Started).Round(time.Minute).String()
}

// Build reads a client's month. month is like "2026-12".
func Build(ctx context.Context, db *store.DB, clientID, month string, now time.Time) (Report, error) {
	loc, err := time.LoadLocation(store.ReportTimeZone)
	if err != nil {
		loc = time.FixedZone("EAT", 3*60*60)
	}
	start, err := time.ParseInLocation("2006-01", month, loc)
	if err != nil {
		return Report{}, fmt.Errorf("month must look like 2026-12")
	}
	end := start.AddDate(0, 1, 0)
	rep := Report{Month: start.Format("January 2006"), GeneratedAt: now.In(loc)}

	err = db.System(ctx, func(tx *store.SystemTx) error {
		c, err := tx.GetClient(ctx, clientID)
		if err != nil {
			return err
		}
		rep.ClientName = c.Name
		// Read-only: summaries are written by the retention job alone, so a
		// report can never disturb them. They are at most one retention
		// interval behind.
		days, err := tx.ClientStats(ctx, clientID, start, end.AddDate(0, 0, -1))
		if err != nil {
			return err
		}
		rep.Rows = summarise(days)
		incs, err := tx.ClientIncidents(ctx, clientID, start, end)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for _, d := range days {
			names[d.PlanID] = d.PlanName
		}
		for _, i := range incs {
			name := names[i.PlanID]
			if name == "" {
				p, err := tx.GetPlan(ctx, i.PlanID)
				if err == nil {
					name = p.Name
				}
			}
			rep.Incidents = append(rep.Incidents, Incident{Plan: name, Network: i.Network, Cause: i.Cause,
				Started: i.StartedAt.In(loc), Ended: inLoc(i.EndedAt, loc)})
		}
		return nil
	})
	return rep, err
}

func inLoc(t *time.Time, loc *time.Location) *time.Time {
	if t == nil {
		return nil
	}
	v := t.In(loc)
	return &v
}

// summarise folds daily rows into one row per plan and network.
func summarise(days []store.DayStats) []Row {
	// Grouped by plan ID: plan names need not be unique.
	type key struct{ plan, network string }
	rows := map[key]*Row{}
	p50s := map[key][]int64{}
	var order []key
	for _, d := range days {
		k := key{d.PlanID, d.Network}
		r, ok := rows[k]
		if !ok {
			r = &Row{Plan: d.PlanName, Network: d.Network}
			rows[k] = r
			order = append(order, k)
		}
		r.Tests += d.Total
		r.Delivered += d.Delivered
		r.Late += d.Late
		r.Missing += d.Missing
		r.Failed += d.Failed
		r.SenderChanged += d.SenderChanged
		r.TextChanged += d.TextChanged
		r.Receipts += d.Receipts
		r.FalseDelivery += d.FalseDelivery
		r.EarlyReceipt += d.EarlyReceipt
		r.FalseFailure += d.FalseFailure
		if d.P50DelayMS != nil {
			p50s[k] = append(p50s[k], *d.P50DelayMS)
		}
		if d.P95DelayMS != nil && (r.WorstDailyP95MS == nil || *d.P95DelayMS > *r.WorstDailyP95MS) {
			v := *d.P95DelayMS
			r.WorstDailyP95MS = &v
		}
	}
	out := make([]Row, 0, len(order))
	for _, k := range order {
		r := rows[k]
		if xs := p50s[k]; len(xs) > 0 {
			slices.Sort(xs)
			m := xs[len(xs)/2]
			r.MedianDailyP50MS = &m
		}
		out = append(out, *r)
	}
	return out
}

func seconds(ms *int64) string {
	if ms == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f s", float64(*ms)/1000)
}

// Text writes the report as plain text.
func (r Report) Text(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "SMS delivery report: %s, %s\n", r.ClientName, r.Month)
	fmt.Fprintf(&b, "Generated %s\n\n", r.GeneratedAt.Format("2 Jan 2006 15:04 MST"))
	if len(r.Rows) == 0 {
		b.WriteString("No tests in this month.\n")
	}
	for _, row := range r.Rows {
		fmt.Fprintf(&b, "%s on %s: %d tests\n", row.Plan, row.Network, row.Tests)
		fmt.Fprintf(&b, "  delivered on time %s, late %s, missing %s, failed to send %s\n",
			row.Rate(row.Delivered), row.Rate(row.Late), row.Rate(row.Missing), row.Rate(row.Failed))
		fmt.Fprintf(&b, "  median daily delay %s, slowest day's 95th percentile %s (messages that arrived)\n",
			seconds(row.MedianDailyP50MS), seconds(row.WorstDailyP95MS))
	}
	if changes := r.ContentChanges(); len(changes) > 0 {
		b.WriteString("\nMessages that arrived changed:\n")
		for _, row := range changes {
			fmt.Fprintf(&b, "  %s on %s: sender ID changed %d, text changed %d\n", row.Plan, row.Network, row.SenderChanged, row.TextChanged)
		}
	}
	if rows := r.ReceiptRows(); len(rows) > 0 {
		b.WriteString("\nDelivery receipts compared with our phones:\n")
		for _, row := range rows {
			fmt.Fprintf(&b, "  %s on %s: %d receipts; said delivered but never arrived %d, said delivered too early %d, said failed but arrived %d\n",
				row.Plan, row.Network, row.Receipts, row.FalseDelivery, row.EarlyReceipt, row.FalseFailure)
		}
	}
	fmt.Fprintf(&b, "\nIncidents: %d\n", len(r.Incidents))
	for _, i := range r.Incidents {
		fmt.Fprintf(&b, "  %s  %s on %s  (%s)  %s\n", i.Started.Format("2 Jan 15:04"), i.Plan, i.Network, i.Duration(), i.Cause)
	}
	b.WriteString("\nTests spoiled by a fault in our own phones are not counted.\n")
	_, err := io.WriteString(w, b.String())
	return err
}

var page = template.Must(template.New("report").Funcs(template.FuncMap{"seconds": seconds}).Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>SMS delivery report: {{.ClientName}}, {{.Month}}</title>
<style>
body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;color:#1a1a1a;max-width:900px;margin:2rem auto;padding:0 1rem;line-height:1.45}
h1{font-size:1.5rem;margin-bottom:.2rem}h2{font-size:1.15rem;margin-top:2rem}
.meta{color:#555;margin-top:0}table{border-collapse:collapse;width:100%;font-size:.92rem}
th,td{text-align:left;padding:.45rem .5rem;border-bottom:1px solid #ddd}th{background:#f4f4f4}
td.num{text-align:right;font-variant-numeric:tabular-nums}.note{color:#555;font-size:.88rem;margin-top:2rem}
@media print{body{margin:0}}
</style></head><body>
<h1>SMS delivery report</h1>
<p class="meta">{{.ClientName}} &middot; {{.Month}} &middot; generated {{.GeneratedAt.Format "2 Jan 2006 15:04 MST"}}</p>
<h2>Delivery by plan and network</h2>
{{if .Rows}}<table><thead><tr><th>Plan</th><th>Network</th><th>Tests</th><th>On time</th><th>Late</th><th>Missing</th><th>Failed to send</th><th>Median daily delay</th><th>Slowest day p95</th></tr></thead><tbody>
{{range .Rows}}<tr><td>{{.Plan}}</td><td>{{.Network}}</td><td class="num">{{.Tests}}</td><td class="num">{{.Rate .Delivered}}</td><td class="num">{{.Rate .Late}}</td><td class="num">{{.Rate .Missing}}</td><td class="num">{{.Rate .Failed}}</td><td class="num">{{seconds .MedianDailyP50MS}}</td><td class="num">{{seconds .WorstDailyP95MS}}</td></tr>
{{end}}</tbody></table>{{else}}<p>No tests in this month.</p>{{end}}
{{with .ContentChanges}}<h2>Messages that arrived changed</h2>
<p>These messages reached the phone, but with a different sender ID or wording from the one your plan expects.</p>
<table><thead><tr><th>Plan</th><th>Network</th><th>Sender ID changed</th><th>Text changed</th></tr></thead><tbody>
{{range .}}<tr><td>{{.Plan}}</td><td>{{.Network}}</td><td class="num">{{.SenderChanged}}</td><td class="num">{{.TextChanged}}</td></tr>
{{end}}</tbody></table>{{end}}
{{with .ReceiptRows}}<h2>Delivery receipts compared with our phones</h2>
<p>The receipts your SMS provider sent you, checked against what actually reached our phones.</p>
<table><thead><tr><th>Plan</th><th>Network</th><th>Receipts</th><th>Said delivered, never arrived</th><th>Said delivered too early</th><th>Said failed, but arrived</th></tr></thead><tbody>
{{range .}}<tr><td>{{.Plan}}</td><td>{{.Network}}</td><td class="num">{{.Receipts}}</td><td class="num">{{.FalseDelivery}}</td><td class="num">{{.EarlyReceipt}}</td><td class="num">{{.FalseFailure}}</td></tr>
{{end}}</tbody></table>{{end}}
<h2>Incidents ({{len .Incidents}})</h2>
{{if .Incidents}}<table><thead><tr><th>Started</th><th>Plan</th><th>Network</th><th>Duration</th><th>Cause</th></tr></thead><tbody>
{{range .Incidents}}<tr><td>{{.Started.Format "2 Jan 15:04"}}</td><td>{{.Plan}}</td><td>{{.Network}}</td><td>{{.Duration}}</td><td>{{.Cause}}</td></tr>
{{end}}</tbody></table>{{else}}<p>No incidents in this month.</p>{{end}}
<p class="note">Measured from real phones on each network. Delays are for messages that arrived: the median daily delay is the middle of the days' median delays, and the slowest day p95 is the highest daily 95th percentile. Tests spoiled by a fault in our own phones are not counted. Times are East Africa Time.</p>
</body></html>
`))

// HTML writes the report as a self-contained HTML page.
func (r Report) HTML(w io.Writer) error { return page.Execute(w, r) }
