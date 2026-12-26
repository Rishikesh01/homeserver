package main

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"github.com/spf13/cobra"
)

// addMoveCmds adds `hsctl apps where|move`: where the apps run, and moving them to another server
// and back.
func (a *app) addMoveCmds(apps *cobra.Command) {
	where := &cobra.Command{Use: "where", Short: "Where the apps run: this server, or the server they were moved to",
		Args: cobra.NoArgs, RunE: a.inRepo(func(*cobra.Command, []string) error {
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "APP\tRUNS ON\tVPN NAME\tLEADS TO\tMOVED\tSNAPSHOT")
			astray := false
			for _, p := range a.move.Where() {
				snap := p.Snapshot
				if len(snap) > 8 {
					snap = snap[:8]
				}
				// Where the name leads is what NetBird's zone was last told, read from this
				// server's own records: nothing is asked of the network here.
				url, leads, addr := a.access.Name(p.App)
				if url != "" && leads != p.On {
					astray = true
					leads += " !!"
				}
				if addr != "" {
					leads += " (" + addr + ")"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", p.App, p.On, orDash(url), orDash(leads), orDash(p.MovedAt), orDash(snap))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			place, together := a.move.Place()
			if !together {
				fmt.Printf("\n!! The apps aren't all in one place. They move together: sudo hsctl apps move --to %s (or --to homeserver)\n", place)
			} else if astray {
				fmt.Printf("\n!! A name doesn't lead to where its app runs (a move was cut off). This finishes it, and moves nothing again: "+
					"sudo hsctl apps move --to %s\n", place)
			}
			return nil
		})}

	move := &cobra.Command{Use: "move --to PLACE", Short: "Move the apps, all together, to another server or back to this one [root]",
		Long: "Moves the apps to a server registered with `hsctl server add` or made with `hsctl server create`, to the\n" +
			"control plane's VPS (--to vps, while the control plane runs on one hsctl made), or back here\n" +
			"(--to homeserver). They move together: every app that is switched on, but Pi-hole, which answers the\n" +
			"home network and stays at home. Between two servers: bring them home first, then move them on.\n\n" +
			"The apps are stopped where they run, backed up as they are at that moment, restored from that snapshot\n" +
			"at the new place and started there: nothing written to them is lost on the way. Then the move is\n" +
			"written down, their names are pointed at the new place, and what is left of them at the old one is\n" +
			"removed (on this server their data stays, unused, until they come back or you delete it).\n\n" +
			"If anything fails before the move is written down, or you press Ctrl-C, the apps are started again where\n" +
			"they were and what was made at the new place is removed. If something stops it after that — the power,\n" +
			"the connection — run the same command again: with the apps on record at that place already, it only\n" +
			"finishes what is left and moves nothing a second time. `hsctl apps where` says where they are on record.\n\n" +
			"On a server the apps are reached at their VPN names only (https://<app>.<your app domain>), also while\n" +
			"this server is off: the server gets a front door of its own on its NetBird address, with a certificate\n" +
			"for the app names. That needs a Cloudflare token for servers, stored once: hsctl infra token\n" +
			"cloudflare-servers. Each app's port is also published on that machine's loopback, for ssh -L; nothing\n" +
			"is opened to the internet.\n\n" +
			"--source-gone brings the apps home from a server that can't be reached any more, as the newest snapshot\n" +
			"has them (or the one --snapshot names). What was written to them on that server after that snapshot is\n" +
			"lost, so it asks first.\n\n" +
			"Apps on another server aren't updated by `hsctl updates`: they keep the image versions they moved with\n" +
			"until they're moved again.",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("apps move", 0, func(c *cobra.Command, _ []string) error {
			// The backup a move starts with reads Docker's volume files, and the files it restores
			// keep their owners only when root extracts them.
			if err := backup.RequireRoot("apps move", "it takes a backup and restores the apps' files with their owners"); err != nil {
				return err
			}
			var o relocate.MoveOptions
			o.To, _ = c.Flags().GetString("to")
			o.SourceGone, _ = c.Flags().GetBool("source-gone")
			o.Snapshot, _ = c.Flags().GetString("snapshot")
			return a.confirmed(c, func(confirm string) error {
				o.Confirm = confirm
				return a.move.Move(o)
			})
		}))}
	move.Flags().String("confirm", "", "the word a move asks for when it gives data up (it says which, and why)")
	move.Flags().String("to", "", "where to: a server's name (hsctl server list), vps, or homeserver")
	move.Flags().Bool("source-gone", false, "with --to homeserver: the server the apps run on can't be reached any more, so nothing is stopped or backed up there")

	move.Flags().String("snapshot", "", "with --source-gone: the snapshot the apps come back as, when it isn't to be the newest (ids: hsctl backup list)")

	apps.AddCommand(where, move)
}

// serverCmd is `hsctl server …`: the machines apps can be moved to.
func (a *app) serverCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "server", Aliases: []string{"servers"}, Short: "The machines of yours an app can be moved to (hsctl apps move)",
		Long: "Registers machines of your own that an app can be moved to. hsctl reaches them over SSH with its own\n" +
			"key and installs nothing of itself there: a machine needs Linux, Docker with its compose plugin usable\n" +
			"by the login user, and tar. The control plane's VPS needs no registering: it's called vps.\n\n" +
			"hsctl can also make such a server at a VPS provider (server create), whatever runs the control plane,\n" +
			"and delete it again (server destroy)."}

	add := &cobra.Command{Use: "add NAME USER@HOST", Short: "Register a machine, show the key it has to accept, and pin its SSH host key",
		Args: cobra.ExactArgs(2), RunE: a.inRepo(a.locked("server add", 0, func(c *cobra.Command, args []string) error {
			port, _ := c.Flags().GetInt("port")
			if err := relocate.ValidName(args[0]); err != nil {
				return err
			}
			// A server whose making broke off stands at its provider under that name, off the
			// record: `server destroy NAME` must keep meaning that one, and only that one. (A name
			// on record is refused as taken, by AddServer.)
			_, taken := a.move.LoadState().Servers[args[0]]
			if at := a.access.AppServerProvider(args[0]); at != "" && !taken {
				return fmt.Errorf("a server called %s stands at %s: hsctl began making it there. Finish it (hsctl server create %s) "+
					"or delete it (hsctl server destroy %s) — or pick another name for this machine", args[0], at, args[0], args[0])
			}
			return a.move.AddServer(args[0], args[1], port)
		}))}
	add.Flags().Int("port", 22, "the machine's SSH port")

	list := &cobra.Command{Use: "list", Short: "The registered machines, and what's on each", Args: cobra.NoArgs,
		RunE: a.inRepo(func(*cobra.Command, []string) error {
			servers := a.move.Servers()
			if len(servers) == 0 {
				fmt.Println("no servers yet — register one with: hsctl server add <name> <user@host>, or make one at a VPS provider: hsctl server create <name> --provider <provider> --region <region>")
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			for i, s := range servers {
				if i == 0 {
					fmt.Fprintln(tw, "NAME\tLOGIN\tPORT\tMADE AT\tHOLDS")
				}
				port := s.Port
				if port == 0 {
					port = 22
				}
				at := ""
				if m := s.Made; m != nil {
					at = m.Provider + " " + m.Region
				}
				fmt.Fprintf(tw, "%s\t%s@%s\t%d\t%s\t%s\n", s.Name, s.User, s.Host, port, orDash(at), orDash(strings.Join(s.Uses, "; ")))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if vps, ok := a.move.VPS(); ok && a.move.LoadState().Servers[relocate.VPS] == (relocate.Server{}) {
				fmt.Printf("\nThe control plane's VPS (%s) can take apps too, as: vps\n", vps.Host)
			}
			return nil
		})}

	remove := &cobra.Command{Use: "remove NAME", Short: "Forget a machine (refused while an app runs on it)",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("server remove", 0, func(_ *cobra.Command, args []string) error {
			if err := a.move.RemoveServer(args[0]); err != nil {
				return err
			}
			fmt.Printf("Removed %s. Nothing was changed on the machine itself.\n", args[0])
			return nil
		}))}

	check := &cobra.Command{Use: "check NAME", Short: "Log in to a machine and check it can run an app (Linux, Docker, compose, tar; free disk and memory)",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(func(_ *cobra.Command, args []string) error {
			r, err := a.move.CheckServer(args[0])
			if err != nil {
				return err
			}
			fmt.Printf("%s: %s, Docker compose %s, tar %s\n", args[0], r.OS, orDash(r.Compose), map[bool]string{true: "yes", false: "missing"}[r.Tar])
			fmt.Printf("free: %s of disk where Docker keeps its volumes, %s of memory\n", relocate.Bytes(r.FreeDisk), relocate.Bytes(r.FreeMem))
			if p := r.Problems(); len(p) > 0 {
				return errors.New(args[0] + " can't run an app yet:\n  - " + strings.Join(p, "\n  - "))
			}
			fmt.Printf("%s can run the apps: sudo hsctl apps move --to %s\n", args[0], args[0])
			return nil
		})}

	create := &cobra.Command{Use: "create NAME", Short: "Make a server for apps at a VPS provider, or bring the one made before up to date",
		Long: "Makes a server at a VPS provider (hsctl infra providers) that apps can be moved to, whatever runs the\n" +
			"control plane: NetBird Cloud, this server or a VPS. Nothing on it is open to the internet but SSH from\n" +
			"this line's address: its apps are reached over the VPN only. It needs the provider's keys, stored once\n" +
			"(hsctl infra token <provider> --file <file>), and costs what the provider charges for the plan.\n\n" +
			"hsctl waits until it answers with Docker installed, then lists it as a machine apps can be moved to:\n" +
			"sudo hsctl apps move --to NAME. Run it again for the same server to bring its firewall up to\n" +
			"date with this line's address, or to change its plan. Delete it with: hsctl server destroy NAME",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("server create", 0, func(c *cobra.Command, args []string) error {
			name := args[0]
			o := access.AppServerOptions{Name: name}
			o.Provider, _ = c.Flags().GetString("provider")
			o.Region, _ = c.Flags().GetString("region")
			o.Plan, _ = c.Flags().GetString("plan")
			prev, err := a.move.CanMake(name, o.Provider)
			if err != nil {
				return err
			}
			// Made before: what isn't said again stays as it was.
			if prev != nil {
				// On record, and no Terraform state for it here (infra/state/ lost, say on a rebuilt
				// homeserver): Terraform would plan a second server under the same name, and the
				// record would then lead to that one — away from the one the apps are on.
				// (A state that is there and holds nothing — the server was deleted, and forgetting
				// it broke off — is none of that: Terraform makes the one server again.)
				if !a.access.AppServerState(prev.Provider, name) {
					return fmt.Errorf("%s is on record as made at %s (%s), but this box has no Terraform state for it, so hsctl can't "+
						"bring it up to date: it would make a second server instead. If its firewall has to learn this line's address, "+
						"change that in %s's console (SSH, port 22). To have hsctl forget it: hsctl server destroy %s",
						name, prev.Provider, cmp.Or(prev.Name, access.AppServerName(name)), prev.Provider, name)
				}
				o.Holds = a.move.Uses(name)
				o.Provider = cmp.Or(o.Provider, prev.Provider)
				o.Region = cmp.Or(o.Region, prev.Region)
				o.Plan = cmp.Or(o.Plan, prev.Plan)
			} else if at := a.access.AppServerProvider(name); at != "" && o.Provider == "" {
				o.Provider = at // made, and not yet on record: its making broke off
			}
			if o.Provider == "" {
				return errors.New("say which provider to make it at: --provider <name> (hsctl infra providers lists them, with their regions)")
			}
			if at := a.access.AppServerProvider(name); at != "" && at != o.Provider {
				return fmt.Errorf("a server called %s already stands at %s — delete it first (hsctl server destroy %s), or pick another name", name, at, name)
			}
			record := func(m access.MadeServer) error {
				return a.move.RecordMade(name, relocate.Server{Host: m.IP, User: m.User,
					Made: &relocate.Made{Provider: o.Provider, Region: o.Region, Plan: o.Plan, Name: m.Name, SSHFrom: m.SSHFrom}})
			}
			return a.confirmed(c, func(confirm string) error {
				o.Confirm = confirm
				m, err := a.access.CreateAppServer(o, a.move.Busy, record)
				if err != nil {
					return err
				}
				fmt.Printf("\n%s is ready at %s (%s at %s).\n", name, m.IP, m.Name, o.Provider)
				if fp, _ := access.Keys(a.repo).Pinned(net.JoinHostPort(m.IP, "22")); fp != "" {
					fmt.Printf("Its SSH host key is pinned: %s\n", fp)
				}
				fmt.Printf("Move the apps there: sudo hsctl apps move --to %s\n", name)
				return nil
			})
		}))}
	create.Flags().String("provider", "", "the VPS provider to make it at (hsctl infra providers)")
	create.Flags().String("region", "", "the provider's region: pick one near the people who use the apps")
	create.Flags().String("plan", "", "the provider's plan (its size); empty for the provider's default")
	create.Flags().String("confirm", "", "the name to type when Terraform would replace or delete something")

	destroy := &cobra.Command{Use: "destroy NAME", Short: "Delete a server hsctl made, at its provider (refused while anything of an app is on it)",
		Long: "Deletes a server made with `hsctl server create` at its provider, with its address and firewall, and\n" +
			"forgets it. Asks for its name first.\n\n" +
			"It is refused while the apps run there: bring them home first (sudo hsctl apps move --to homeserver).\n" +
			"If the server no longer answers, add --source-gone: they come back as the last backup has them.",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("server destroy", 0, func(c *cobra.Command, args []string) error {
			return a.destroyServer(c, args[0])
		}))}
	destroy.Flags().String("confirm", "", "the server's name, to confirm deleting it")

	cmd.AddCommand(add, list, remove, check, create, destroy)
	return cmd
}

// destroyServer is `hsctl server destroy NAME`.
func (a *app) destroyServer(c *cobra.Command, name string) error {
	if err := relocate.ValidName(name); err != nil {
		return err
	}
	srv, made := a.move.MadeServer(name)
	prov := a.access.AppServerProvider(name)
	switch {
	case made:
		prov = srv.Made.Provider
		// Nothing of an app goes with the server: the apps are brought home first.
		if clear := a.move.HowToClear(name); len(clear) > 0 {
			return fmt.Errorf("%s isn't deleted while something of an app is on it. Clear it first:\n  - %s\nThen: hsctl server destroy %s",
				name, strings.Join(clear, "\n  - "), name)
		}
		// The same machine registered a second time, under another name, with an app on it.
		if err := a.move.Busy(srv.Host); err != nil {
			return fmt.Errorf("%s isn't deleted: %w", name, err)
		}
	case prov != "":
		// Made, but its making broke off before it was recorded: no app was moved to it under
		// that name. A machine registered under the same name is another machine and stays on
		// record — unless it is this very server, registered by its address: then what is on it counts.
		if ip := a.access.AppServerIP(prov, name); ip != "" {
			if err := a.move.Busy(ip); err != nil {
				return fmt.Errorf("%s isn't deleted: %w", name, err)
			}
		}
	default:
		if _, registered := a.move.LoadState().Servers[name]; registered {
			return fmt.Errorf("hsctl didn't make %s, so it can't delete it: to forget the machine, hsctl server remove %s", name, name)
		}
		return fmt.Errorf("there's no server called %s that hsctl made — see: hsctl server list", name)
	}
	if err := a.move.Writable(); err != nil {
		return err
	}
	lines, want, standing, err := a.access.PlanDestroyAppServer(prov, name)
	if err != nil {
		return err
	}
	if !standing && !made {
		return fmt.Errorf("nothing of %s stands at %s any more", name, prov)
	}
	// Without its Terraform state (infra/state/ lost, say on a rebuilt homeserver) hsctl can't tell
	// whether the server still stands, nor delete it: it is only forgotten, and said so.
	lost := !standing && !a.access.AppServerState(prov, name)
	atProvider := name
	if made && srv.Made.Name != "" {
		atProvider = srv.Made.Name
	}
	switch {
	case lost:
		lines = append(lines, fmt.Sprintf("This box has no Terraform state for it, so nothing is deleted at %s: hsctl only forgets it. "+
			"If %s still runs there, delete it in %s's console, with its address and firewall", prov, atProvider, prov))
	case !standing:
		lines = append(lines, fmt.Sprintf("Nothing of it stands at %s any more: hsctl forgets it", prov))
	}
	return a.confirmed(c, func(confirm string) error {
		if strings.TrimSpace(confirm) != name {
			return &infra.ConfirmError{Losses: lines, Want: name}
		}
		if standing {
			if err := a.access.DestroyAppServer(prov, name, want); err != nil {
				return err
			}
		}
		if err := a.move.ForgetMade(name); err != nil {
			return err
		}
		switch {
		case lost:
			fmt.Printf("Forgot %s. Nothing was deleted at %s: this box has no Terraform state for it.\n"+
				"If %s still runs there, delete it in %s's console, with its address and firewall: it costs money until then.\n",
				name, prov, atProvider, prov)
		case !standing:
			fmt.Printf("Forgot %s: nothing of it stood at %s any more.\n", name, prov)
		default:
			fmt.Printf("Deleted %s at %s.\n", name, prov)
		}
		return nil
	})
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
