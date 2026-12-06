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
			fmt.Fprintln(tw, "APP\tRUNS ON\tOLD COPY KEPT ON\tMOVED\tSNAPSHOT")
			for _, p := range a.move.Where() {
				snap := p.Snapshot
				if len(snap) > 8 {
					snap = snap[:8]
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.App, p.On, orDash(p.Previous), orDash(p.MovedAt), orDash(snap))
			}
			return tw.Flush()
		})}

	move := &cobra.Command{Use: "move APP", Short: "Move an app to another server, or back to this one; the old copy is kept until remove-old [root]",
		Long: "Moves one app to a server registered with `hsctl server add`, to the control plane's VPS (--to vps,\n" +
			"while the control plane runs on one hsctl made), or back here (--to homeserver).\n\n" +
			"A backup is taken first, and the app's data in that snapshot (or the one --snapshot names) is restored\n" +
			"on the destination. The app keeps running where it is until it answers at the new place; then it is\n" +
			"stopped at the old one, which keeps its data so the move can be undone by moving it back. Delete\n" +
			"that copy with `hsctl apps remove-old` once you're sure.\n\n" +
			"On a server the app's port is published on that machine's loopback only, under the number it has on\n" +
			"the home network: nothing is opened to the internet.\n\n" +
			"Coming back from a server, no fresh backup can be taken yet: the app returns as it was in a snapshot\n" +
			"of this server's backups, so one has to be chosen with --snapshot or --latest. Pi-hole stays at home.",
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
			return a.move.Move(o)
		}))}
	move.Flags().String("to", "", "where to: a server's name (hsctl server list), vps, or homeserver")
	move.Flags().String("snapshot", "", "restore this snapshot's data instead of the one the move takes (ids: hsctl backup list)")
	move.Flags().Bool("latest", false, "coming back from a server: restore the newest snapshot, without what changed on the server since")
	move.Flags().Bool("source-gone", false, "the server the app runs on can't be reached any more: don't stop it there, keep no old copy")

	removeOld := &cobra.Command{Use: "remove-old APP", Short: "Delete the stopped copy an app left where it ran before its last move",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("apps remove-old", 0, func(c *cobra.Command, args []string) error {
			return a.confirmed(c, func(confirm string) error { return a.move.RemoveOld(args[0], confirm) })
		}))}
	removeOld.Flags().String("confirm", "", "the app's name, to confirm deleting its old copy")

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
