package notify

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/classify"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Every email answers the same questions, in this order: what happened, what
// it likely means, what to do, when, and why the reader is getting it. They
// are written for someone who has never seen our terms: no "runs",
// "self-tests" or UTC times.

type section struct{ title, text string }

func compose(sections []section, times []string, why, ref string) string {
	var b strings.Builder
	for _, s := range sections {
		if s.text != "" {
			fmt.Fprintf(&b, "%s\n%s\n\n", s.title, s.text)
		}
	}
	b.WriteString("WHEN\n")
	for _, t := range times {
		b.WriteString(t + "\n")
	}
	fmt.Fprintf(&b, "\nWHY YOU ARE GETTING THIS\n%s\n\nReference: %s\n", why, ref)
	return truncateRunes(b.String(), 20000)
}

const (
	happened = "WHAT HAPPENED"
	means    = "WHAT IT LIKELY MEANS"
	todo     = "WHAT TO DO"

	whyClient = "lastmile tests your messages on real phones, and this address is set to receive its alerts."
	whyOwner  = "This address is set as the owner of this lastmile server. Clients do not get this email."
)

// kenyaTime writes a time the way a reader in Kenya expects it.
func kenyaTime(t time.Time) string {
	return t.In(store.Nairobi).Format("Monday 2 January 2006, 3:04 PM") + " Kenya time"
}

func networkName(n string) string {
	if n == "" {
		return n
	}
	return strings.ToUpper(n[:1]) + n[1:]
}

func subjectLine(format string, args ...any) string {
	return truncateRunes("[lastmile] "+fmt.Sprintf(format, args...), 200)
}

// evidence is what an incident stores about the decision behind it.
type evidence struct {
	classify.Decision
	ClosedBecause string `json:"closed_because"`
}

func incidentEmail(in store.IncidentNotice, info IncidentInfo) (string, string) {
	times := []string{"Detected: " + kenyaTime(info.StartedAt)}
	closed := in.Event == "incident.closed"
	if closed && info.EndedAt != nil {
		times = append(times, "Closed: "+kenyaTime(*info.EndedAt))
	}
	switch in.Scope {
	case "client":
		return clientIncidentEmail(in, times, closed)
	case "probe":
		return probeIncidentEmail(in, info, times, closed)
	default:
		return networkIncidentEmail(in, times, closed)
	}
}

func clientIncidentEmail(in store.IncidentNotice, times []string, closed bool) (string, string) {
	var ev evidence
	_ = json.Unmarshal(in.ClassifierInputs, &ev) // unreadable evidence only makes the email more general
	net := networkName(in.Network)
	plan := in.PlanName

	if closed {
		if ev.ClosedBecause == store.ClosedTestsStopped {
			return subjectLine("%s: alert closed, no longer testing on %s", plan, net), compose([]section{
				{happened, fmt.Sprintf("Tests for %q on %s have stopped, so we closed this alert. This does not mean the problem is fixed: we can no longer see it.", plan, net)},
				{todo, "If you turned the test plan off or removed this network, nothing. If you did not expect testing to stop, please contact us."},
			}, times, whyClient, in.ID)
		}
		return subjectLine("%s: fixed, codes are arriving on %s again", plan, net), compose([]section{
			{happened, fmt.Sprintf("The latest tests for %q on %s arrived on time, so this problem is over.", plan, net)},
			{todo, "Nothing. We keep testing and will email you if it comes back."},
		}, times, whyClient, in.ID)
	}

	what := fmt.Sprintf("Several tests in a row for %q on %s failed.", plan, net)
	var n int
	if _, err := fmt.Sscanf(in.Cause, "%d tests in a row", &n); err == nil && n > 1 {
		what = fmt.Sprintf("The last %d tests for %q on %s failed.", n, plan, net)
	}
	switch {
	case ev.Inputs.Outcome == classify.TriggerFailed && ev.Inputs.TriggerStatus != 0:
		return subjectLine("%s: your system is returning an error (%s test)", plan, net), compose([]section{
			{happened, what + fmt.Sprintf(" When we asked your system to send the latest test code, it answered with an error (HTTP %d), so we could not test delivery.", ev.Inputs.TriggerStatus)},
			{means, "The problem is in the system that sends your codes, before the message reaches your SMS provider. Real customers may not be getting codes either."},
			{todo, "Ask your technical team to check the service behind the address in this test plan, at the time below. If you changed its password or key, update it in the test plan too."},
		}, times, whyClient, in.ID)
	case ev.Inputs.Outcome == classify.TriggerFailed:
		return subjectLine("%s: we cannot use the address in your test plan", plan), compose([]section{
			{happened, what + " We could not use the web address in the test plan, so no test code was sent."},
			{means, "The address is wrong, or it is not a public https address. This says nothing about your real customers' codes."},
			{todo, "Check the address in this test plan and correct it."},
		}, times, whyClient, in.ID)
	}

	subject, last := "%s: codes are not arriving on %s", " In the latest one, the code never reached our phone."
	proof := "did not get them"
	if ev.Inputs.Outcome == classify.Late {
		subject, last = "%s: codes are arriving late on %s", " In the latest one, the code arrived, but later than the limit in your test plan."
		proof = "got them late"
	}
	likely := "Customers on " + net + " may have the same problem."
	if total, failed := ev.Inputs.SelfTestsTotal, ev.Inputs.SelfTestsFailed; total > 0 {
		ours := "The messages our own phones send each other on " + net + " got through at the same time"
		if failed > 0 {
			ours = "Most of the messages our own phones send each other on " + net + " got through at the same time"
		}
		likely = ours + ", so the " + net + " network looks fine. The problem is most likely with your SMS provider's route to " + net + ". " + likely
	}
	return subjectLine(subject, plan, net), compose([]section{
		{happened, what + last},
		{means, likely},
		{todo, "Ask your SMS provider to check its route to " + net + ", and give them the time below. If they say the messages were delivered, tell them a real phone on " + net + " " + proof + "."},
	}, times, whyClient, in.ID)
}

func probeIncidentEmail(in store.IncidentNotice, info IncidentInfo, times []string, closed bool) (string, string) {
	if closed {
		return subjectLine("Resolved: a test phone"), compose([]section{
			{happened, "The phone is checking in again, or it was removed. Before that: " + info.Cause + "."},
			{todo, "Nothing."},
		}, times, whyOwner, in.ID)
	}
	return subjectLine("Problem: a test phone has gone quiet"), compose([]section{
		{happened, info.Cause + "."},
		{means, "The phone is off, has no battery or internet, or Android stopped the app. No tests are scheduled on it, and tests it spoiled are not counted against clients."},
		{todo, "Check its power and Wi-Fi, then open Termux on it. The steps are in docs/runbooks.md, under \"A phone has gone quiet\"."},
	}, times, whyOwner, in.ID)
}

func networkIncidentEmail(in store.IncidentNotice, times []string, closed bool) (string, string) {
	net := networkName(in.Network)
	if closed {
		return subjectLine("Resolved: %s network", net), compose([]section{
			{happened, "The problem on " + net + " is closed: our own messages are getting through again, or we stopped testing there."},
			{todo, "Nothing."},
		}, times, whyOwner, in.ID)
	}
	return subjectLine("Problem: %s network", net), compose([]section{
		{happened, "Several of our own messages in a row on " + net + " arrived late or not at all."},
		{means, net + " itself is having trouble, or our SIM on it is (no airtime, or blocked). Client tests that fail now are not blamed on the client."},
		{todo, "Check airtime and signal on our " + net + " SIMs. If they are fine, wait for the network to recover."},
	}, times, whyOwner, in.ID)
}

func messages(n int) string {
	if n == 1 {
		return "1 test message"
	}
	return fmt.Sprintf("%d test messages", n)
}

func alertEmail(a store.AlertNotice) (string, string) {
	net := networkName(a.Network)
	times := []string{"First: " + kenyaTime(a.FirstAt), "Latest: " + kenyaTime(a.LastAt)}
	if a.Runs == 1 {
		times = []string{kenyaTime(a.LastAt)}
	}
	it, was := "them", "were"
	if a.Runs == 1 {
		it, was = "it", "was"
	}
	if a.Kind == store.AlertFalseDelivery {
		return subjectLine("%s: reported as delivered on %s, but never arrived", a.PlanName, net), compose([]section{
			{happened, fmt.Sprintf("Your SMS provider reported %s for %q on %s as delivered, but our phone never got %s.", messages(a.Runs), a.PlanName, net, it)},
			{means, "A supplier on this route may be confirming messages it did not deliver. Customers may be missing codes while your provider's report looks fine."},
			{todo, fmt.Sprintf("Send your SMS provider the time below and ask which supplier carried %s, and for proof of delivery from %s itself.", it, net)},
		}, times, whyClient, a.ID)
	}

	var what, likely, do string
	if a.SenderChanged > 0 {
		what += fmt.Sprintf("\n- The sender name was different: %s", messages(a.SenderChanged))
		likely = "Your provider, or one of its suppliers, probably moved your messages to another route that does not keep your sender name. Customers may think the message is a scam."
		do = "Ask your SMS provider why your sender name changed on " + net + ", and to move your messages back to a route that keeps it. If you changed the sender name yourself, update it in the test plan."
	}
	if a.TextChanged > 0 {
		what += fmt.Sprintf("\n- The text was different: %s", messages(a.TextChanged))
		if a.SenderChanged == 0 {
			likely = "Either someone on the route is editing your messages, or your own wording changed and the test plan still has the old text."
			do = "First check that the text in the test plan matches what you send today. If it does, ask your SMS provider who is changing your messages on " + net + "."
		} else {
			do += " Do the same check for the text."
		}
	}
	return subjectLine("%s: messages are arriving changed on %s", a.PlanName, net), compose([]section{
		{happened, fmt.Sprintf("%s for %q on %s arrived, but %s not the same as in your test plan:%s", capitalise(messages(a.Runs)), a.PlanName, net, was, what)},
		{means, likely},
		{todo, do},
	}, times, whyClient, a.ID)
}

func capitalise(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
