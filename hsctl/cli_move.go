package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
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

	move := &cobra.Command{Use: "move APP", Short: "Move an app to another server, or back to this one; the old copy is kept until remove-old [root]",
		Long: "Moves one app to a server registered with `hsctl server add`, to the control plane's VPS (--to vps,\n" +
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
			"until it's moved again.",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("apps move", 0, func(c *cobra.Command, args []string) error {
			// The backup a move starts with reads Docker's volume files, and the files it restores
			// keep their owners only when root extracts them.
			if err := backup.RequireRoot("apps move", "it takes a backup and restores the app's files with their owners"); err != nil {
				return err
			}
			o := relocate.MoveOptions{App: args[0]}
			o.To, _ = c.Flags().GetString("to")
			o.Snapshot, _ = c.Flags().GetString("snapshot")
			o.Latest, _ = c.Flags().GetBool("latest")
			o.SourceGone, _ = c.Flags().GetBool("source-gone")
			// Asked for only when the move would replace an old copy that holds what no backup has.
			return a.confirmed(c, func(confirm string) error {
				o.Confirm = confirm
				return a.move.Move(o)
			})
		}))}
	move.Flags().String("confirm", "", "the app's name, when the move replaces a copy that may hold data no backup has (the move says so and asks)")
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
			"by the login user, and tar. The control plane's VPS needs no registering: it's called vps."}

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
				fmt.Println("no servers yet — register one with: hsctl server add <name> <user@host>")
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			for i, s := range servers {
				if i == 0 {
					fmt.Fprintln(tw, "NAME\tLOGIN\tPORT\tHOLDS")
				}
				port := s.Port
				if port == 0 {
					port = 22
				}
				fmt.Fprintf(tw, "%s\t%s@%s\t%d\t%s\n", s.Name, s.User, s.Host, port, orDash(strings.Join(s.Uses, "; ")))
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

	cmd.AddCommand(add, list, remove, check)
	return cmd
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
