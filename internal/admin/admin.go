// Package admin implements the operator commands run with "lastmile admin".
// They run on the server (for example with docker exec), so there is no
// admin HTTP API to attack. Every change is written to the audit log.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/netguard"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/sms"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Env is what the commands need.
type Env struct {
	DB    *store.DB
	Keys  *secure.Keys
	Out   io.Writer
	Actor string // recorded in the audit log
	Guard netguard.Options
}

type command struct {
	usage string
	run   func(ctx context.Context, e Env, args []string) error
}

var commands = map[string]command{}

func register(name, usage string, run func(ctx context.Context, e Env, args []string) error) {
	commands[name] = command{usage: usage, run: run}
}

// Usage lists the commands.
func Usage() string {
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	slices.Sort(names)
	var b strings.Builder
	b.WriteString("admin commands:\n")
	for _, n := range names {
		fmt.Fprintf(&b, "  lastmile admin %s %s\n", n, commands[n].usage)
	}
	return b.String()
}

// ErrUsage means the arguments were wrong; the caller prints Usage.
var ErrUsage = errors.New("usage")

// Run executes "lastmile admin <group> <action> [flags]".
func Run(ctx context.Context, e Env, args []string) error {
	if len(args) < 2 {
		return ErrUsage
	}
	c, ok := commands[args[0]+" "+args[1]]
	if !ok {
		return ErrUsage
	}
	return c.run(ctx, e, args[2:])
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func parse(fs *flag.FlagSet, args []string, required ...string) error {
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", ErrUsage, fs.Arg(0))
	}
	for _, r := range required {
		if fs.Lookup(r).Value.String() == "" {
			return fmt.Errorf("%w: --%s is required", ErrUsage, r)
		}
	}
	return nil
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func checkLen(name, v string, max int) error {
	if len(v) == 0 || len(v) > max {
		return fmt.Errorf("--%s must be 1 to %d characters", name, max)
	}
	return nil
}

func oneOf(name, v string, allowed ...string) error {
	if !slices.Contains(allowed, v) {
		return fmt.Errorf("--%s must be one of: %s", name, strings.Join(allowed, ", "))
	}
	return nil
}

func init() {
	// Clients ----------------------------------------------------------------
	register("client create", "--name NAME [--plan pilot] [--email ADDRESS]", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("client create")
		name := fs.String("name", "", "")
		plan := fs.String("plan", "pilot", "")
		email := fs.String("email", "", "")
		if err := parse(fs, args, "name"); err != nil {
			return err
		}
		if err := checkLen("name", *name, 200); err != nil {
			return err
		}
		if err := checkLen("plan", *plan, 50); err != nil {
			return err
		}
		if *email != "" && (len(*email) > 320 || !strings.Contains(*email, "@")) {
			return errors.New("--email is not a valid address")
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			c, err := tx.CreateClient(ctx, *name, *plan, *email)
			if err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, c.ID, "client.create", map[string]any{"name": c.Name, "plan": c.Plan}); err != nil {
				return err
			}
			return printJSON(e.Out, c)
		})
	})
	register("client list", "", func(ctx context.Context, e Env, args []string) error {
		if err := parse(newFlags("client list"), args); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			cs, err := tx.ListClients(ctx)
			if err != nil {
				return err
			}
			return printJSON(e.Out, cs)
		})
	})
	for _, action := range []string{"suspend", "activate"} {
		status := map[string]string{"suspend": "suspended", "activate": "active"}[action]
		register("client "+action, "--id CLIENT_ID", func(ctx context.Context, e Env, args []string) error {
			fs := newFlags("client " + action)
			id := fs.String("id", "", "")
			if err := parse(fs, args, "id"); err != nil {
				return err
			}
			return e.DB.System(ctx, func(tx *store.SystemTx) error {
				if err := tx.SetClientStatus(ctx, *id, status); err != nil {
					return err
				}
				_, err := fmt.Fprintf(e.Out, "client %s is now %s\n", *id, status)
				if err != nil {
					return err
				}
				return tx.Audit(ctx, e.Actor, *id, "client."+action, nil)
			})
		})
	}

	// API keys ---------------------------------------------------------------
	register("key create", "--client CLIENT_ID --name NAME", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("key create")
		client := fs.String("client", "", "")
		name := fs.String("name", "", "")
		if err := parse(fs, args, "client", "name"); err != nil {
			return err
		}
		if err := checkLen("name", *name, 100); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			c, err := tx.GetClient(ctx, *client)
			if err != nil {
				return err
			}
			if c.Internal {
				return errors.New("the internal client cannot have API keys")
			}
			token, k, err := tx.CreateAPIKey(ctx, c.ID, *name)
			if err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, c.ID, "key.create", map[string]any{"key_id": k.ID, "prefix": k.Prefix}); err != nil {
				return err
			}
			_, err = fmt.Fprintf(e.Out, "API key for %s (shown once; give it to the client securely):\n%s\nkey id: %s\n", c.Name, token, k.ID)
			return err
		})
	})
	register("key list", "--client CLIENT_ID", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("key list")
		client := fs.String("client", "", "")
		if err := parse(fs, args, "client"); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			ks, err := tx.ListAPIKeys(ctx, *client)
			if err != nil {
				return err
			}
			return printJSON(e.Out, ks)
		})
	})
	register("key revoke", "--id KEY_ID", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("key revoke")
		id := fs.String("id", "", "")
		if err := parse(fs, args, "id"); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			if err := tx.RevokeAPIKey(ctx, *id); err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, "", "key.revoke", map[string]any{"key_id": *id}); err != nil {
				return err
			}
			_, err := fmt.Fprintf(e.Out, "key %s revoked\n", *id)
			return err
		})
	})

	// Probes -----------------------------------------------------------------
	register("probe create", "--name NAME --town TOWN", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("probe create")
		name := fs.String("name", "", "")
		town := fs.String("town", "", "")
		if err := parse(fs, args, "name", "town"); err != nil {
			return err
		}
		if err := checkLen("name", *name, 100); err != nil {
			return err
		}
		if err := checkLen("town", *town, 100); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			token, p, err := tx.CreateProbe(ctx, *name, *town)
			if err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, "", "probe.create", map[string]any{"probe_id": p.ID, "name": p.Name}); err != nil {
				return err
			}
			_, err = fmt.Fprintf(e.Out, "probe %s created (id %s)\ntoken (shown once; put it in the phone's config.env):\n%s\n", p.Name, p.ID, token)
			return err
		})
	})
	register("probe list", "", func(ctx context.Context, e Env, args []string) error {
		if err := parse(newFlags("probe list"), args); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			ps, err := tx.ListProbes(ctx)
			if err != nil {
				return err
			}
			return printJSON(e.Out, ps)
		})
	})
	register("probe revoke", "--id PROBE_ID   (lost or retired phone: locks it out and retires its SIMs)", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("probe revoke")
		id := fs.String("id", "", "")
		if err := parse(fs, args, "id"); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			if err := tx.RevokeProbe(ctx, *id); err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, "", "probe.revoke", map[string]any{"probe_id": *id}); err != nil {
				return err
			}
			_, err := fmt.Fprintf(e.Out, "probe %s revoked; its SIMs are retired\n", *id)
			return err
		})
	})
	register("probe rotate-token", "--id PROBE_ID", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("probe rotate-token")
		id := fs.String("id", "", "")
		if err := parse(fs, args, "id"); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			token, err := tx.RotateProbeToken(ctx, *id)
			if err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, "", "probe.rotate_token", map[string]any{"probe_id": *id}); err != nil {
				return err
			}
			_, err = fmt.Fprintf(e.Out, "new token (shown once; the old one no longer works):\n%s\n", token)
			return err
		})
	})

	// Self-tests -------------------------------------------------------------
	register("selftest enable", "[--networks safaricom,airtel,telkom] [--interval 7200]   (our phones text each other to tell network faults from client faults)",
		func(ctx context.Context, e Env, args []string) error {
			fs := newFlags("selftest enable")
			networks := fs.String("networks", "safaricom,airtel,telkom", "")
			interval := fs.Int("interval", 7200, "")
			if err := parse(fs, args); err != nil {
				return err
			}
			return setSelfTests(ctx, e, *networks, *interval, true)
		})
	register("selftest disable", "[--networks safaricom,airtel,telkom]", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("selftest disable")
		networks := fs.String("networks", "safaricom,airtel,telkom", "")
		if err := parse(fs, args); err != nil {
			return err
		}
		return setSelfTests(ctx, e, *networks, 7200, false)
	})

	// Number hosting -------------------------------------------------------
	register("hosting allocate", "--client CLIENT_ID --sim SIM_ID --webhook https://...   (lend a hosting SIM to a testing platform)",
		func(ctx context.Context, e Env, args []string) error {
			fs := newFlags("hosting allocate")
			client := fs.String("client", "", "")
			sim := fs.String("sim", "", "")
			hook := fs.String("webhook", "", "")
			if err := parse(fs, args, "client", "sim", "webhook"); err != nil {
				return err
			}
			if _, err := netguard.ValidateURL(*hook, e.Guard); err != nil {
				return errors.New("--webhook must be a public https address")
			}
			return e.DB.System(ctx, func(tx *store.SystemTx) error {
				c, err := tx.GetClient(ctx, *client)
				if err != nil {
					return err
				}
				if c.Internal {
					return errors.New("cannot lend numbers to the internal client")
				}
				secret, a, err := tx.CreateAllocation(ctx, e.Keys, c.ID, *sim, *hook, time.Now())
				if errors.Is(err, store.ErrConflict) {
					return errors.New("that SIM is already lent; end its allocation first")
				}
				if err != nil {
					return err
				}
				if err := tx.Audit(ctx, e.Actor, c.ID, "hosting.allocate", map[string]any{"allocation_id": a.ID, "sim_id": *sim}); err != nil {
					return err
				}
				_, err = fmt.Fprintf(e.Out, "allocation %s created for %s\nwebhook signing secret (shown once; give it to the platform securely):\n%s\n", a.ID, c.Name, secret)
				return err
			})
		})
	register("hosting end", "--id ALLOCATION_ID", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("hosting end")
		id := fs.String("id", "", "")
		if err := parse(fs, args, "id"); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			if err := tx.EndAllocation(ctx, *id, time.Now()); err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, "", "hosting.end", map[string]any{"allocation_id": *id}); err != nil {
				return err
			}
			_, err := fmt.Fprintf(e.Out, "allocation %s ended\n", *id)
			return err
		})
	})
	register("hosting list", "", func(ctx context.Context, e Env, args []string) error {
		if err := parse(newFlags("hosting list"), args); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			as, err := tx.ListAllocations(ctx)
			if err != nil {
				return err
			}
			return printJSON(e.Out, as)
		})
	})
	register("usage show", "--client CLIENT_ID [--month 2026-12]   (counts for invoicing)", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("usage show")
		client := fs.String("client", "", "")
		month := fs.String("month", time.Now().In(store.Nairobi).Format("2006-01"), "")
		if err := parse(fs, args, "client"); err != nil {
			return err
		}
		start, err := time.Parse("2006-01", *month)
		if err != nil {
			return errors.New("--month must look like 2026-12")
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			days, err := tx.UsageForClient(ctx, *client, start, start.AddDate(0, 1, -1))
			if err != nil {
				return err
			}
			totals := map[string]int64{}
			for _, d := range days {
				totals[d.Metric] += d.Count
			}
			return printJSON(e.Out, map[string]any{"client_id": *client, "month": *month, "totals": totals})
		})
	})

	// SIMs -------------------------------------------------------------------
	register("sim add", "--probe PROBE_ID --slot 0 --network safaricom|airtel|telkom --msisdn 07XXXXXXXX [--role shared|dedicated|hosting|rotation] [--owner personal|company] [--registration-ref REF]",
		func(ctx context.Context, e Env, args []string) error {
			fs := newFlags("sim add")
			probe := fs.String("probe", "", "")
			slot := fs.Int("slot", -1, "")
			network := fs.String("network", "", "")
			msisdn := fs.String("msisdn", "", "")
			role := fs.String("role", "shared", "")
			owner := fs.String("owner", "personal", "")
			ref := fs.String("registration-ref", "", "")
			if err := parse(fs, args, "probe", "network", "msisdn"); err != nil {
				return err
			}
			if *slot < 0 || *slot > 3 {
				return errors.New("--slot must be 0 to 3")
			}
			if err := oneOf("network", *network, "safaricom", "airtel", "telkom"); err != nil {
				return err
			}
			if err := oneOf("role", *role, "shared", "dedicated", "hosting", "rotation"); err != nil {
				return err
			}
			if err := oneOf("owner", *owner, "personal", "company"); err != nil {
				return err
			}
			if len(*ref) > 200 {
				return errors.New("--registration-ref too long")
			}
			number, err := sms.NormalizeKenyanMSISDN(*msisdn)
			if err != nil {
				return err
			}
			return e.DB.System(ctx, func(tx *store.SystemTx) error {
				sim, err := tx.AddSIM(ctx, e.Keys, store.NewSIM{
					ProbeID: *probe, Slot: *slot, Network: *network, MSISDN: number,
					Role: *role, Owner: *owner, RegistrationRef: *ref,
				})
				if errors.Is(err, store.ErrConflict) {
					return errors.New("that number is already registered, or the slot already has an active SIM")
				}
				if err != nil {
					return err
				}
				if err := tx.Audit(ctx, e.Actor, "", "sim.add", map[string]any{"sim_id": sim.ID, "probe_id": sim.ProbeID, "network": sim.Network}); err != nil {
					return err
				}
				return printJSON(e.Out, sim)
			})
		})
	register("sim list", "[--probe PROBE_ID]", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("sim list")
		probe := fs.String("probe", "", "")
		if err := parse(fs, args); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			sims, err := tx.ListSIMs(ctx, *probe)
			if err != nil {
				return err
			}
			type row struct {
				store.SIM
				Number string `json:"number"`
			}
			out := make([]row, 0, len(sims))
			for _, s := range sims {
				n, err := e.Keys.Decrypt(s.MSISDNEnc(), store.PurposeMSISDN)
				if err != nil {
					return err
				}
				out = append(out, row{SIM: s, Number: string(n)})
			}
			if err := tx.Audit(ctx, e.Actor, "", "sim.list", nil); err != nil {
				return err
			}
			return printJSON(e.Out, out)
		})
	})
	register("sim retire", "--id SIM_ID", func(ctx context.Context, e Env, args []string) error {
		fs := newFlags("sim retire")
		id := fs.String("id", "", "")
		if err := parse(fs, args, "id"); err != nil {
			return err
		}
		return e.DB.System(ctx, func(tx *store.SystemTx) error {
			if err := tx.RetireSIM(ctx, *id); err != nil {
				return err
			}
			if err := tx.Audit(ctx, e.Actor, "", "sim.retire", map[string]any{"sim_id": *id}); err != nil {
				return err
			}
			_, err := fmt.Fprintf(e.Out, "sim %s retired\n", *id)
			return err
		})
	})
}

func setSelfTests(ctx context.Context, e Env, networks string, interval int, enabled bool) error {
	if interval < 60 || interval > 86400 {
		return errors.New("--interval must be 60 to 86400 seconds")
	}
	var list []string
	for _, n := range strings.Split(networks, ",") {
		n = strings.TrimSpace(n)
		if err := oneOf("networks", n, "safaricom", "airtel", "telkom"); err != nil {
			return err
		}
		if !slices.Contains(list, n) {
			list = append(list, n)
		}
	}
	return e.DB.System(ctx, func(tx *store.SystemTx) error {
		plans, err := tx.EnsureSelfTestPlans(ctx, list, interval, enabled)
		if err != nil {
			return err
		}
		if err := tx.Audit(ctx, e.Actor, "", "selftest.set", map[string]any{"networks": list, "interval": interval, "enabled": enabled}); err != nil {
			return err
		}
		for _, p := range plans {
			if _, err := fmt.Fprintf(e.Out, "%s: enabled=%v every %ds\n", p.Name, p.Enabled, p.IntervalSeconds); err != nil {
				return err
			}
		}
		return nil
	})
}
