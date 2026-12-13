package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/remote"
	"github.com/spf13/cobra"
)

// secretsCmd shows the generated logins, read live from the .env files (the source of
// truth the stack already needs) — there's no separate plaintext copy to manage.
func (a *app) secretsCmd() *cobra.Command {
	s := &cobra.Command{Use: "secrets", Short: "Show the generated logins (from the .env files)"}
	show := &cobra.Command{Use: "show", Short: "Print the logins (read from the .env files)",
		Args: cobra.NoArgs, RunE: a.inRepo(func(cmd *cobra.Command, _ []string) error {
			a.secrets.ShowSSHKey, _ = cmd.Flags().GetBool("ssh-key")
			return a.secrets.Show()
		})}
	show.Flags().Bool("ssh-key", false, "also print hsctl's private SSH key, to save a copy of it (otherwise only its fingerprint)")
	s.AddCommand(show)
	s.AddCommand(&cobra.Command{Use: "rotate-vw-admin",
		Short: "Generate a NEW Vaultwarden /admin token, store it Argon2-hashed, recreate the container",
		Args:  cobra.NoArgs, RunE: a.inRepo(a.locked("secrets rotate-vw-admin", 0, func(*cobra.Command, []string) error {
			return a.secrets.RotateVWAdmin()
		}))})
	s.AddCommand(&cobra.Command{Use: "set-ui-password [password]",
		Short: "Set the dashboard's admin password (random if you don't give one) and restart the dashboard",
		Args:  cobra.MaximumNArgs(1), RunE: a.inRepo(func(_ *cobra.Command, args []string) error {
			pw := ""
			if len(args) == 1 {
				pw = args[0]
			}
			return a.secrets.SetUIPassword(pw)
		})})
	s.AddCommand(&cobra.Command{Use: "rotate-ssh-key",
		Short: "Make a new SSH key for hsctl and bring the VPS and every server apps were moved to over to it",
		Long: "hsctl logs in to the VPS it made, and to the servers apps are moved to, with one SSH key. This makes a\n" +
			"new one. On each server the new key is added, a login with it is tried, and only then is the old key\n" +
			"removed there. A server that can't be reached keeps the old key, which hsctl keeps as well until a\n" +
			"later run of this command has reached it: no server is ever left that hsctl can't log in to.",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("secrets rotate-ssh-key", 0, func(*cobra.Command, []string) error {
			return a.rotateSSHKey()
		}))})
	return s
}

// rotateSSHKey replaces hsctl's SSH key on every server on record.
func (a *app) rotateSSHKey() error {
	keys := access.Keys(a.repo)
	targets := append(a.access.Logins(), a.move.Logins()...)
	left, err := remote.Rotation{Keys: keys, Out: os.Stdout}.Run(targets)
	if err != nil {
		return err
	}
	_, print, _ := keys.Private()
	if len(left) > 0 {
		return fmt.Errorf("the new key (%s) is in use, but %s still only take%s the old one, which hsctl keeps and goes on using "+
			"there. Once that is reachable, run this again to finish: hsctl secrets rotate-ssh-key",
			print, strings.Join(left, ", "), map[bool]string{true: "s", false: ""}[len(left) == 1])
	}
	fmt.Printf("\nhsctl's SSH key is now %s, on %d server(s); the old one is gone. Save the new one: hsctl secrets show\n", print, len(targets))
	return nil
}
