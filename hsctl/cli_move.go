package main

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"github.com/spf13/cobra"
)

// addMoveCmds adds `hsctl apps where|move|remove-old`: where each app runs, and moving one to
// another server and back.
func (a *app) addMoveCmds(apps *cobra.Command) {
	where := &cobra.Command{Use: "where", Short: "Where each app runs: this server, or a server it was moved to",
		Args: cobra.NoArgs, RunE: a.inRepo(func(*cobra.Command, []string) error {
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "APP\tRUNS ON\tVPN NAME\tLEADS TO\tOLD COPY KEPT ON\tMOVED\tSNAPSHOT")
			var astray []string
			for _, p := range a.move.Where() {
				snap := p.Snapshot
				if len(snap) > 8 {
					snap = snap[:8]
				}
				// Where the name leads is what NetBird's zone was last told, read from this
				// server's own records: nothing is asked of the network here.
				url, leads, addr := a.access.Name(p.App)
				if url != "" && leads != p.On {
					astray = append(astray, fmt.Sprintf("%s runs on %s but its name leads to %s", p.App, p.On, leads))
				}
				if p.Unfinished != "" && p.Named {
					astray = append(astray, fmt.Sprintf("a move of %s to %s was cut off after the app was started there: it may be in use there, and "+
						"no backup covers it until the move is finished (sudo hsctl apps move %s --to %s)", p.App, p.Unfinished, p.App, p.Unfinished))
				} else if p.Unfinished != "" {
					astray = append(astray, fmt.Sprintf("a move of %s to %s was cut off before the app ran there; %s is still on %s (if it is "+
						"stopped: sudo hsctl up, or run the move again)", p.App, p.Unfinished, p.App, p.On))
				}
				if addr != "" {
					leads += " (" + addr + ")"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.App, p.On, orDash(url), orDash(leads), orDash(p.Previous), orDash(p.MovedAt), orDash(snap))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			for _, l := range astray {
				if strings.Contains(l, "was cut off") {
					fmt.Printf("\n!! %s\n", l)
					continue
				}
				fmt.Printf("\n!! %s — moving it again puts that right (sudo hsctl apps move)\n", l)
			}
			return nil
		})}

	move := &cobra.Command{Use: "move APP... | --all", Short: "Move apps to another server, or back to this one; the old copy is kept until remove-old [root]",
		Long: "Moves an app to a server registered with `hsctl server add`, to the control plane's VPS (--to vps,\n" +
			"while the control plane runs on one hsctl made), or back here (--to homeserver). Pi-hole stays at home.\n\n" +
			"The app is stopped where it runs, backed up as it is at that moment, restored from that snapshot at\n" +
			"the new place and started there: nothing written to it is lost on the way. The place it leaves keeps\n" +
			"its data, stopped, so the move can be undone by moving it back; delete that copy with\n" +
			"`hsctl apps remove-old` once you're sure. If anything fails, or you press Ctrl-C, the app is started\n" +
			"again where it was and what was made at the new place is removed (the step under way is finished first).\n\n" +
			"On a server the app is reached at its VPN name only (https://<app>.<your app domain>), also while this\n" +
			"server is off: the server gets a front door of its own on its NetBird address, with a certificate for\n" +
			"the app names. That needs a Cloudflare token for servers, stored once: hsctl infra token\n" +
			"cloudflare-servers. The app's port is also published on that machine's loopback, for ssh -L; nothing\n" +
			"is opened to the internet.\n\n" +
			"--snapshot restores an older snapshot instead: the app then keeps running until it answers at the new\n" +
			"place, and what changed since that snapshot stays behind in the copy that's kept. From another server\n" +
			"(--snapshot or --latest) that copy is then the only place those changes are: moving the app back there\n" +
			"replaces it, and asks for the app's name first. --source-gone brings an app back from a server that\n" +
			"can't be reached any more, out of a snapshot (--snapshot or --latest).\n\n" +
			"An app on another server isn't updated by `hsctl update`: it keeps the image versions it moved with\n" +
			"until it's moved again.\n\n" +
			"Name several apps, or --all for every app that can go there, and they are moved one after the other,\n" +
			"each as above. Every app is checked before the first one moves; with --all, one that can't go is left\n" +
			"out and said why. When a move fails, that app is started again where it was, the ones before it stay\n" +
			"moved and the rest aren't started: the same command again moves what is left.",
		Args: cobra.ArbitraryArgs, RunE: a.inRepo(a.locked("apps move", 0, func(c *cobra.Command, args []string) error {
			// The backup a move starts with reads Docker's volume files, and the files it restores
			// keep their owners only when root extracts them.
			if err := backup.RequireRoot("apps move", "it takes a backup and restores the app's files with their owners"); err != nil {
				return err
			}
			var o relocate.MoveOptions
			o.To, _ = c.Flags().GetString("to")
			o.Snapshot, _ = c.Flags().GetString("snapshot")
			o.Latest, _ = c.Flags().GetBool("latest")
			o.SourceGone, _ = c.Flags().GetBool("source-gone")
			all, _ := c.Flags().GetBool("all")
			switch {
			case all && len(args) > 0:
				return errors.New("name the apps to move, or --all for every app that can go: not both")
			case !all && len(args) == 0:
				return errors.New("say which app to move (hsctl apps where lists them), or --all for every app that can go")
			case all && strings.TrimSpace(o.To) == "":
				return errors.New("say where to: --to <server>, --to vps or --to homeserver (the servers: hsctl server list)")
			case all && o.SourceGone:
				return errors.New("--source-gone gives up an app's copy on its server without stopping it, so it isn't for every app at once: " +
					"name the apps that were on the server that is gone")
			}
			if len(args) == 1 {
				o.App = args[0]
				// Asked for only when the move would replace an old copy that holds what no backup has.
				return a.confirmed(c, func(confirm string) error {
					o.Confirm = confirm
					return a.move.Move(o)
				})
			}
			apps := args
			if all {
				var left []string
				apps, left = a.move.Movable(o.To, o)
				for _, l := range left {
					fmt.Printf("left out: %s\n", l)
				}
				switch {
				case len(apps) == 0 && len(left) == 0:
					fmt.Printf("Every app that can move is on %s already.\n", o.To)
					return nil
				case len(apps) == 0:
					return fmt.Errorf("no app can be moved to %s as things are", o.To)
				}
				fmt.Printf("Moving to %s, one after the other: %s\n", o.To, strings.Join(apps, ", "))
			}
			return a.confirmedEach(c, func(confirm string) error {
				o.Confirm = confirm
				return a.move.MoveMany(apps, o)
			})
		}))}
	move.Flags().String("confirm", "", "the app's name, when the move replaces a copy that may hold data no backup has (the move says so and asks); "+
		"moving several apps, the names of those that ask, with commas between")
	move.Flags().Bool("all", false, "every app that can go there: not Pi-hole, not one switched off, and none already there")
	move.Flags().String("to", "", "where to: a server's name (hsctl server list), vps, or homeserver")
	move.Flags().String("snapshot", "", "restore this older snapshot's data instead of the app as it is now (ids: hsctl backup list)")
	move.Flags().Bool("latest", false, "from a server: restore the newest snapshot there is, without fetching what changed on the server since")
	move.Flags().Bool("source-gone", false, "the server the app runs on can't be reached any more: don't stop it or fetch from it, keep no old copy (needs --snapshot or --latest)")

	removeOld := &cobra.Command{Use: "remove-old APP", Short: "Delete the stopped copy an app left where it ran before its last move",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("apps remove-old", 0, func(c *cobra.Command, args []string) error {
			unreachable, _ := c.Flags().GetBool("unreachable")
			return a.confirmed(c, func(confirm string) error { return a.move.RemoveOld(args[0], confirm, unreachable) })
		}))}
	removeOld.Flags().String("confirm", "", "the app's name, to confirm deleting its old copy")
	removeOld.Flags().Bool("unreachable", false, "if the server with the old copy can't be reached, forget the copy instead (nothing is deleted there)")

	apps.AddCommand(where, move, removeOld)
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

	remove := &cobra.Command{Use: "remove NAME", Short: "Forget a machine (refused while an app, or an app's old copy, is on it)",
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
			fmt.Printf("%s can run an app: sudo hsctl apps move <app> --to %s\n", args[0], args[0])
			return nil
		})}

	create := &cobra.Command{Use: "create NAME", Short: "Make a server for apps at a VPS provider, or bring the one made before up to date",
		Long: "Makes a server at a VPS provider (hsctl infra providers) that apps can be moved to, whatever runs the\n" +
			"control plane: NetBird Cloud, this server or a VPS. Nothing on it is open to the internet but SSH from\n" +
			"this line's address: its apps are reached over the VPN only. It needs the provider's keys, stored once\n" +
			"(hsctl infra token <provider> --file <file>), and costs what the provider charges for the plan.\n\n" +
			"hsctl waits until it answers with Docker installed, then lists it as a machine apps can be moved to:\n" +
			"sudo hsctl apps move <app> --to NAME. Run it again for the same server to bring its firewall up to\n" +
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
				fmt.Printf("Move an app there: sudo hsctl apps move <app> --to %s\n", name)
				return nil
			})
		}))}
	create.Flags().String("provider", "", "the VPS provider to make it at (hsctl infra providers)")
	create.Flags().String("region", "", "the provider's region: pick one near the people who use the apps")
	create.Flags().String("plan", "", "the provider's plan (its size); empty for the provider's default")
	create.Flags().String("confirm", "", "the name to type when Terraform would replace or delete something")

	destroy := &cobra.Command{Use: "destroy NAME", Short: "Delete a server hsctl made, at its provider (refused while anything of an app is on it, unless --force)",
		Long: "Deletes a server made with `hsctl server create` at its provider, with its address and firewall, and\n" +
			"forgets it. Asks for its name first.\n\n" +
			"It is refused while an app runs there, an app's old copy is kept there, or a move there is unfinished.\n" +
			"--force deletes it all the same, after clearing it: each app that runs there is brought home (or back\n" +
			"to the server its old copy is kept on), with its data as it is there when the server answers, else\n" +
			"from its newest backup (what was written there since that backup is then lost); old copies there are\n" +
			"deleted with it; unfinished moves there are given up. Bringing an app back takes a backup and\n" +
			"restores files, so --force then needs sudo. Ctrl-C stops it between two steps: the server is then kept.",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("server destroy", 0, func(c *cobra.Command, args []string) error {
			name := args[0]
			force, _ := c.Flags().GetBool("force")
			return a.destroyServer(c, name, force)
		}))}
	destroy.Flags().Bool("force", false, "delete it even with apps on it: bring them home (or back to their old copy) first, from their newest backup if need be")
	destroy.Flags().String("confirm", "", "the server's name, to confirm deleting it")

	cmd.AddCommand(add, list, remove, check, create, destroy)
	return cmd
}

// destroyServer is `hsctl server destroy NAME [--force]`.
func (a *app) destroyServer(c *cobra.Command, name string, force bool) error {
	if err := relocate.ValidName(name); err != nil {
		return err
	}
	srv, made := a.move.MadeServer(name)
	prov := a.access.AppServerProvider(name)
	switch {
	case made:
		prov = srv.Made.Provider
	case prov != "":
		// Made, but its making broke off before it was recorded.
	default:
		if _, registered := a.move.LoadState().Servers[name]; registered {
			return fmt.Errorf("hsctl didn't make %s, so it can't delete it: to forget the machine, hsctl server remove %s", name, name)
		}
		return fmt.Errorf("there's no server called %s that hsctl made — see: hsctl server list", name)
	}
	uses := a.move.Uses(name)
	if len(uses) > 0 && !force {
		return fmt.Errorf("%s still holds: %s.\nMove the apps away (sudo hsctl apps move <app> --to homeserver) and delete their old copies "+
			"(hsctl apps remove-old <app>) first, or delete it with everything on it: sudo hsctl server destroy %s --force",
			name, strings.Join(uses, "; "), name)
	}
	if len(uses) > 0 {
		if err := backup.RequireRoot("server destroy --force", "it brings the apps on the server home, which takes a backup and restores their files with their owners"); err != nil {
			return err
		}
	}
	lines, _, standing, err := a.access.PlanDestroyAppServer(prov, name)
	if err != nil {
		return err
	}
	if !standing && !made {
		return fmt.Errorf("nothing of %s stands at %s any more", name, prov)
	}
	for _, u := range uses {
		switch {
		case strings.HasSuffix(u, " runs there"):
			app := strings.TrimSuffix(u, " runs there")
			back := "home"
			if to := a.move.EvacuatesTo(app); to != relocate.Home {
				back = "back to " + to + " (where its old copy is kept)"
			}
			lines = append(lines, fmt.Sprintf("%s runs there: it is brought %s first, with its data as it is there if the server answers, "+
				"else from its newest backup — then what was written to it there since that backup is lost", app, back))
		case strings.HasPrefix(u, "the old copy of "):
			lines = append(lines, "T"+u[1:]+": it is deleted with the server, and that app's last move can't be undone")
		default:
			lines = append(lines, strings.ToUpper(u[:1])+u[1:]+": it is given up first, and the app stays where it runs")
		}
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
		if len(uses) > 0 {
			if err := a.move.Evacuate(name); err != nil {
				return fmt.Errorf("%w\nThe server was not deleted. Run this again once that is sorted out", err)
			}
		}
		if standing {
			// Planned again: the plan saved above was made before the apps came home.
			if _, want, ok, err := a.access.PlanDestroyAppServer(prov, name); err != nil {
				return err
			} else if ok {
				if err := a.access.DestroyAppServer(prov, name, want); err != nil {
					return err
				}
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

// confirmedEach is confirmed for a move of several apps, where more than one may ask for its name:
// each is asked for in turn (at a terminal; else --confirm names them, with commas between), and
// the run is started again with every name typed so far. A name goes to its app's move alone; the
// apps moved before it are passed over when the run starts again.
func (a *app) confirmedEach(cmd *cobra.Command, run func(confirm string) error) error {
	flag, _ := cmd.Flags().GetString("confirm")
	names := relocate.ConfirmNames(flag)
	for {
		err := run(strings.Join(names, ","))
		var ce *infra.ConfirmError
		if !errors.As(err, &ce) || slices.Contains(names, ce.Want) {
			return err
		}
		if !a.term.CanAsk() {
			return fmt.Errorf("%w (pass it as --confirm %s)", err, strings.Join(append(slices.Clone(names), ce.Want), ","))
		}
		fmt.Fprintf(os.Stderr, "This can't be undone:\n  - %s\n", strings.Join(ce.Losses, "\n  - "))
		if got := a.term.Ask(fmt.Sprintf("Type %s to go ahead", ce.Want), ""); strings.TrimSpace(got) != ce.Want {
			return fmt.Errorf("not confirmed — nothing of %s was deleted, and the apps after it weren't moved", ce.Want)
		}
		names = append(names, ce.Want)
	}
}
