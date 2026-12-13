package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/spf13/cobra"
)

// confirmed runs an operation that may delete or replace something. Such a plan is refused until
// its name has been typed: on a terminal the operator is asked here; elsewhere (the dashboard, a
// script) the refusal says what to pass as --confirm.
func (a *app) confirmed(cmd *cobra.Command, run func(confirm string) error) error {
	confirm, _ := cmd.Flags().GetString("confirm")
	err := run(confirm)
	var ce *infra.ConfirmError
	if !errors.As(err, &ce) {
		return err
	}
	if !a.term.CanAsk() {
		return fmt.Errorf("%w (pass it as --confirm %s)", err, ce.Want)
	}
	fmt.Fprintf(os.Stderr, "This can't be undone:\n  - %s\n", strings.Join(ce.Losses, "\n  - "))
	if got := a.term.Ask(fmt.Sprintf("Type %s to go ahead", ce.Want), ""); strings.TrimSpace(got) != ce.Want {
		return errors.New("not confirmed — nothing was deleted")
	}
	return run(ce.Want)
}

// controlplaneCmd is `hsctl controlplane …`: remote access, and where NetBird's control plane runs.
func (a *app) controlplaneCmd() *cobra.Command {
	status := func(*cobra.Command, []string) error { return a.access.Status() }
	cmd := &cobra.Command{Use: "controlplane", Aliases: []string{"remote"},
		Short: "Remote access over NetBird: set it up, and choose or change where its control plane runs",
		Long: "Remote access makes every app reachable from anywhere over NetBird, at its own name with a publicly\n" +
			"trusted certificate, while https://<lan-ip>:<port> keeps working at home. NetBird's control plane runs\n" +
			"on this server, on a VPS hsctl creates, or at NetBird Cloud. The apps and their data stay on this\n" +
			"server unless you move one yourself (hsctl apps move).",
		Args: cobra.NoArgs, RunE: a.inRepo(status)}

	setup := &cobra.Command{Use: "setup", Short: "Set remote access up (or finish a setup that stopped half-way)",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("controlplane setup", 0, func(c *cobra.Command, _ []string) error {
			f := c.Flags()
			var o access.SetupOptions
			o.On, _ = f.GetString("on")
			o.Domain, _ = f.GetString("domain")
			o.Zone, _ = f.GetString("zone")
			o.URL, _ = f.GetString("url")
			o.Provider, _ = f.GetString("provider")
			o.Region, _ = f.GetString("region")
			o.Plan, _ = f.GetString("plan")
			o.AppDomain, _ = f.GetString("app-domain")
			o.Email, _ = f.GetString("email")
			o.Rebuild, _ = f.GetBool("rebuild")
			return a.confirmed(c, func(confirm string) error {
				o.Confirm = confirm
				return a.access.Setup(o)
			})
		}))}
	sf := setup.Flags()
	sf.String("on", "", "where the control plane runs: "+strings.Join(config.ControlPlanes, ", "))
	sf.String("app-domain", "", "the base the app names live under, e.g. home.example.com (vault.home.example.com, …)")
	sf.String("domain", "", "the control plane's public name, e.g. netbird.example.com (homeserver or vps)")
	sf.String("zone", "", "the DNS zone that holds that name (default: the name without its first label)")
	sf.String("email", "", "your email: the control plane's owner login and the certificates' contact (homeserver or vps)")
	sf.String("provider", "", "where the VPS is made (default "+config.DefaultVPSProvider+"); the choices: hsctl infra providers (vps)")
	sf.String("region", "", "the VPS's region at that provider — pick one near home (vps)")
	sf.String("plan", "", "the VPS's plan (default: the provider's own default) (vps)")
	sf.String("url", "", "the management API of a control plane you don't run (default NetBird Cloud's) (cloud)")
	sf.Bool("rebuild", false, "switch between NetBird Cloud and your own control plane: every device signs in again")
	sf.String("confirm", "", "the name to type for a step that deletes or replaces something")

	move := &cobra.Command{Use: "move", Long: "Moves the control plane with its database, keys and certificate; its public name stays. Nobody signs in\n" +
		"again and no device has to do anything. While it moves — allow up to ten minutes — no device can newly\n" +
		"connect, and connections that go through the control plane's relay drop; direct ones stay up.\n" +
		"A backup is taken first, and the old place is kept, stopped, until `hsctl controlplane remove-old`.",
		Short: "Move the control plane to a VPS, to this server, or to a VPS at another provider; nobody signs in again",
		Args:  cobra.NoArgs, RunE: a.inRepo(a.locked("controlplane move", 0, func(c *cobra.Command, _ []string) error {
			// The backup a move starts with reads Docker's volume files: without root it would save
			// an incomplete snapshot and only then stop.
			if err := backup.RequireRoot("controlplane move", "it takes a backup first, which reads Docker's volume files"); err != nil {
				return err
			}
			var o access.MoveOptions
			o.To, _ = c.Flags().GetString("to")
			o.Provider, _ = c.Flags().GetString("provider")
			o.Region, _ = c.Flags().GetString("region")
			o.Plan, _ = c.Flags().GetString("plan")
			return a.confirmed(c, func(confirm string) error {
				o.Confirm = confirm
				return a.access.Move(o)
			})
		}))}
	move.Flags().String("to", "", "where to: homeserver or vps")
	move.Flags().String("provider", "", "the provider to move to (from a VPS too: straight from one provider to another); the choices: hsctl infra providers")
	move.Flags().String("region", "", "the VPS's region, when moving to one for the first time")
	move.Flags().String("plan", "", "the VPS's plan")
	move.Flags().String("confirm", "", "the name to type for a step that deletes or replaces something")

	restore := &cobra.Command{Use: "restore", Short: "Put a control plane on a VPS back from a backup, onto its server or a new one; nobody signs in again",
		Long: "While the control plane runs on a VPS, every backup fetches a copy of its database. This puts that copy\n" +
			"back: onto the server, or onto a new one that is made when the old one is gone. Devices the control plane\n" +
			"knew at that backup reconnect by themselves; one that joined later joins again.",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("controlplane restore", 0, func(c *cobra.Command, _ []string) error {
			if err := backup.RequireRoot("controlplane restore", "it reads the backup repository"); err != nil {
				return err
			}
			var o access.RestoreOptions
			o.Snapshot, _ = c.Flags().GetString("snapshot")
			return a.confirmed(c, func(confirm string) error {
				o.Confirm = confirm
				return a.access.Restore(o)
			})
		}))}
	restore.Flags().String("snapshot", "", "the snapshot to take the copy from (default: the newest); the ids: hsctl backup list")
	restore.Flags().String("confirm", "", "the name to type for a step that deletes or replaces something")

	rollback := &cobra.Command{Use: "rollback", Short: "Undo the last move: back to where the control plane was, as it was then",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("controlplane rollback", 0, func(c *cobra.Command, _ []string) error {
			unreachable, _ := c.Flags().GetBool("unreachable")
			return a.confirmed(c, func(confirm string) error { return a.access.Rollback(confirm, unreachable) })
		}))}
	rollback.Flags().String("confirm", "", "the name to type for a step that deletes or replaces something")
	rollback.Flags().Bool("unreachable", false, "the VPS the control plane runs on can't be reached any more: go back without stopping anything there")

	removeOld := &cobra.Command{Use: "remove-old", Short: "Delete the control plane's old place after a move (the old VPS, or the stopped copy here)",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("controlplane remove-old", 0, func(c *cobra.Command, _ []string) error {
			return a.confirmed(c, a.access.RemoveOld)
		}))}
	removeOld.Flags().String("confirm", "", "the old place's name, to confirm deleting it")

	up := &cobra.Command{Use: "up", Short: "Start the control plane where it runs", Args: cobra.NoArgs,
		RunE: a.inRepo(a.locked("controlplane up", 0, func(*cobra.Command, []string) error { return a.access.Start() }))}
	down := &cobra.Command{Use: "down", Short: "Stop the control plane (its data is kept; devices keep the tunnels they have)", Args: cobra.NoArgs,
		RunE: a.inRepo(a.locked("controlplane down", 0, func(*cobra.Command, []string) error { return a.access.Stop() }))}
	check := &cobra.Command{Use: "status", Short: "Where the control plane runs, and this server's place on the VPN",
		Args: cobra.NoArgs, RunE: a.inRepo(status)}

	cmd.AddCommand(setup, move, rollback, restore, removeOld, up, down, check)
	return cmd
}

// infraCmd is `hsctl infra …`: the Terraform code under infra/, and the tokens it runs with.
func (a *app) infraCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "infra", Short: "What remote access keeps outside this server (VPS, DNS record, NetBird's configuration), as Terraform code"}

	token := &cobra.Command{Use: "token {cloudflare|cloudflare-servers|netbird|<provider>}", Short: "Store a token Terraform runs with (never shown again)",
		Long: "Stores a token on this server (readable by you only).\n\n" +
			"  cloudflare  an API token with Zone → Zone → Read and Zone → DNS → Edit on your domain's zone\n" +
			"  cloudflare-servers  a second API token with the same two permissions on that zone, for the\n" +
			"              servers apps are moved to (hsctl apps move): each one's front door proves the\n" +
			"              certificate for the app names with it. It must not be the cloudflare token:\n" +
			"              that one never leaves this server\n" +
			"  netbird     a NetBird access token (only for NetBird Cloud; hsctl makes its own otherwise)\n" +
			"  <provider>  a VPS provider's keys (aws, digitalocean, or one you added): the values in the\n" +
			"              order `hsctl infra providers` lists them, separated by a space or on separate\n" +
			"              lines, or as NAME=value lines",
		Args: cobra.ExactArgs(1),
		RunE: a.inRepo(a.locked("infra token", 0, func(c *cobra.Command, args []string) error {
			path, _ := c.Flags().GetString("file")
			if path == "" {
				return errors.New("give the token in a file with --file <path>, or --file - to read it from stdin " +
					"(never as an argument: it would land in your shell history)")
			}
			var b []byte
			var err error
			if path == "-" {
				b, err = io.ReadAll(os.Stdin)
			} else {
				b, err = os.ReadFile(path)
			}
			if err != nil {
				return fmt.Errorf("--file: %w", err)
			}
			if err := a.access.SetToken(access.Token(args[0]), string(b)); err != nil {
				return err
			}
			fmt.Printf("Stored the %s token. It isn't shown again.\n", args[0])
			return nil
		}))}
	token.Flags().String("file", "", "a file holding the token, or - for stdin")

	plan := &cobra.Command{Use: "plan", Short: "Preview what the current settings would change outside this server; applies nothing",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("infra plan", 0, func(*cobra.Command, []string) error {
			a.infra.Out = io.Discard // Terraform's own plan text: the sentences below say the same
			out, err := a.access.Preview()
			if err != nil {
				return err
			}
			roots := make([]string, 0, len(out))
			for r := range out {
				roots = append(roots, string(r))
			}
			sort.Strings(roots)
			for _, r := range roots {
				fmt.Printf("%s:\n", infra.Root(r).Path())
				for _, l := range out[infra.Root(r)] {
					fmt.Printf("  - %s\n", l)
				}
			}
			fmt.Println("\nNetBird's own configuration is planned when it's applied: hsctl controlplane setup")
			return nil
		}))}

	destroy := &cobra.Command{Use: "destroy {<provider>|dns|netbird}", Short: "Tear down everything one root made (asks for its name)",
		Long: "Tears down what a Terraform root made, with the variables it was last applied with:\n" +
			"  <provider>  the VPS made at that provider (aws, digitalocean, …), with its address, firewall and key\n" +
			"  dns         the control plane's public DNS record\n" +
			"  netbird     the groups, policies, setup keys and the VPN-only DNS zone (hsctl's own login at\n" +
			"              NetBird and the group people's devices are in stay: a setup makes the rest again)\n" +
			"To delete only the old server after a move, use: hsctl controlplane remove-old",
		Args: cobra.ExactArgs(1),
		RunE: a.inRepo(a.locked("infra destroy", 0, func(c *cobra.Command, args []string) error {
			root := infra.Root(args[0])
			if root.IsProvider() {
				if err := provider.ValidID(args[0]); err != nil {
					return fmt.Errorf("unknown root %q — dns, netbird, or a VPS provider (hsctl infra providers)", args[0])
				}
			}
			if root == infra.NetBird {
				// Terraform is logged in to NetBird as hsctl's own user, with that user's token:
				// deleted in the same run, they'd take its login away half-way through, and the
				// next setup would have none. The owner's account and the group their devices are in
				// stay as well: NetBird deletes neither. (And a control plane of your own is only
				// reached through its machine: access opens that way for the run.)
				return a.confirmed(c, a.access.DestroyNetBird)
			}
			// What goes with a server besides the server, said before the name is asked for.
			warning := ""
			if root.IsProvider() {
				// The server goes with everything on it, an app that was moved there included. (With
				// no address on record for it, Busy refuses while any server holds an app.)
				// (A root with nothing standing has no server to lose.)
				if a.infra.Applied(root) {
					if err := a.move.Busy(a.access.LoadState().Servers[args[0]].IP); err != nil {
						return err
					}
				}
				var err error
				if warning, err = a.access.CheckDestroy(args[0]); err != nil {
					return err
				}
			}
			p, err := a.infra.PlanDestroy(root)
			if err != nil {
				return err
			}
			if p.Empty() {
				fmt.Printf("%s has nothing left to tear down.\n", root.Path())
				if root.IsProvider() {
					// Torn down some other way: what hsctl still records of the server goes too.
					return a.access.ForgetDestroyed(args[0])
				}
				return nil
			}
			if err := a.confirmed(c, func(confirm string) error {
				err := a.infra.Apply(root, confirm)
				var ce *infra.ConfirmError
				if warning != "" && errors.As(err, &ce) {
					ce.Losses = append(ce.Losses, warning)
				}
				return err
			}); err != nil {
				return err
			}
			if root.IsProvider() {
				return a.access.ForgetDestroyed(args[0])
			}
			return nil
		}))}
	destroy.Flags().String("confirm", "", "the name to type to confirm")

	providers := &cobra.Command{Use: "providers", Short: "The VPS providers the control plane's server can be made at, and what each needs",
		Args: cobra.NoArgs, RunE: a.inRepo(func(cmd *cobra.Command, _ []string) error {
			// Regions and plans are the providers' own, asked again when the last answer is old.
			age := access.ListingAge
			if refresh, _ := cmd.Flags().GetBool("refresh"); refresh {
				age = 0
			}
			if err := a.access.RefreshProviders(age); err != nil {
				fmt.Fprintf(os.Stderr, "%v\n(showing the last list)\n\n", err)
			}
			for _, p := range a.access.Providers() {
				kind := "yours"
				if p.Shipped {
					kind = "comes with hsctl"
				}
				fmt.Printf("%s — %s (%s)\n", p.ID, p.Name, kind)
				if p.Problem != "" {
					fmt.Printf("  NOT USABLE: %s\n\n", strings.ReplaceAll(p.Problem, "\n", "\n  "))
					continue
				}
				if p.Summary != "" {
					fmt.Printf("  %s %s\n", p.Summary, p.Cost)
				}
				var keys, regions, plans []string
				for _, k := range p.Keys {
					keys = append(keys, strings.ToLower(k.Label))
				}
				for _, r := range p.Regions {
					regions = append(regions, r.ID)
				}
				for _, pl := range p.Plans {
					plans = append(plans, pl.ID)
				}
				stored := "missing"
				if p.HasKeys {
					stored = "stored"
				}
				fmt.Printf("  keys (%s): %s\n", stored, strings.Join(keys, ", "))
				if p.KeysHelp != "" {
					fmt.Printf("    %s\n", p.KeysHelp)
				}
				fmt.Printf("  regions: %s\n  plans:   %s (default %s)\n", orAny(regions), orAny(plans), p.Plan())
				if p.InUse {
					fmt.Println("  a server made here is standing")
				}
				fmt.Println()
			}
			fmt.Println("Add one of your own: hsctl infra provider add <folder>   (what the folder holds: infra/providers/README.md)")
			return nil
		})}

	prov := &cobra.Command{Use: "provider", Short: "Add or remove a VPS provider of your own"}
	add := &cobra.Command{Use: "add <folder>", Short: "Add a provider from a folder holding its provider.json and main.tf",
		Long: "Copies the folder's files to infra/providers/<name>/ after checking them against what hsctl needs\n" +
			"from a provider (infra/providers/README.md). The name is the folder's, unless --name says otherwise.\n" +
			"A provider's Terraform code runs on this server with the keys you give it: add only code you trust.",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("infra provider add", 0, func(c *cobra.Command, args []string) error {
			name, _ := c.Flags().GetString("name")
			if name == "" {
				abs, err := filepath.Abs(args[0])
				if err != nil {
					return err
				}
				name = filepath.Base(abs)
			}
			replace, _ := c.Flags().GetBool("replace")
			ents, err := os.ReadDir(args[0])
			if err != nil {
				return err
			}
			files := map[string][]byte{}
			for _, e := range ents {
				if e.IsDir() {
					continue
				}
				b, err := os.ReadFile(filepath.Join(args[0], e.Name()))
				if err != nil {
					return err
				}
				files[e.Name()] = b
			}
			p, err := a.access.AddProvider(name, files, replace)
			if err != nil {
				return err
			}
			fmt.Printf("Added %s (%s). Give it its keys: hsctl infra token %s --file <file>\n", p.Name, p.ID, p.ID)
			fmt.Printf("Then: hsctl controlplane setup --on vps --provider %s --region <region>\n", p.ID)
			return nil
		}))}
	add.Flags().String("name", "", "the provider's name (default: the folder's)")
	add.Flags().Bool("replace", false, "replace a provider of yours that has this name")
	remove := &cobra.Command{Use: "remove <name>", Short: "Remove a provider you added, and its stored keys",
		Args: cobra.ExactArgs(1), RunE: a.inRepo(a.locked("infra provider remove", 0, func(_ *cobra.Command, args []string) error {
			if err := a.access.RemoveProvider(args[0]); err != nil {
				return err
			}
			fmt.Printf("Removed %s.\n", args[0])
			return nil
		}))}
	prov.AddCommand(add, remove)

	providers.Flags().Bool("refresh", false, "ask every provider for its regions and plans now, however recent the last answer")
	sshKey := &cobra.Command{Use: "ssh-key", Short: "Put a saved copy of hsctl's SSH key back (after rebuilding this server)",
		Long: "hsctl logs in to the VPS and to the servers apps were moved to with its own SSH key, which is not in\n" +
			"backups. With a copy of it saved (hsctl secrets show prints it), this puts it back on a rebuilt\n" +
			"homeserver, and those servers are reached again without touching them.",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("infra ssh-key", 0, func(c *cobra.Command, _ []string) error {
			path, _ := c.Flags().GetString("file")
			if path == "" {
				return errors.New("give the file the key is in: --file <file>")
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			print, err := access.Keys(a.repo).Install(b)
			if err != nil {
				return err
			}
			fmt.Printf("hsctl's SSH key is now %s. Delete %s: the key is kept in the homeserver folder.\n", print, path)
			return nil
		}))}
	sshKey.Flags().String("file", "", "the file that holds the private key")
	cmd.AddCommand(token, plan, destroy, providers, prov, sshKey)
	return cmd
}

func orAny(l []string) string {
	if len(l) == 0 {
		return "any (none listed)"
	}
	return strings.Join(l, ", ")
}
