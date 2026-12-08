package main

import (
	"fmt"
	"io"
	"os"

	"github.com/Rishikesh01/homeserver/hsctl/internal/vpn"
	"github.com/spf13/cobra"
)

// vpnCmd is `hsctl vpn [enable|disable|status]`; bare `hsctl vpn` is the status.
func (a *app) vpnCmd() *cobra.Command {
	status := func(*cobra.Command, []string) error { return a.vpn.Status() }
	cmd := &cobra.Command{Use: "vpn", Short: "VPN mode: every app on its own name over NetBird, with public certificates",
		Args: cobra.NoArgs, RunE: a.inRepo(status)}
	enable := &cobra.Command{Use: "enable", Short: "Switch VPN mode on (or re-apply it with new values); LAN access stays as it is",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("vpn enable", 0, a.runVPNEnable))}
	enable.Flags().String("app-domain", "", "the base the app names live under, e.g. home.example.com (vault.home.example.com, …)")
	enable.Flags().String("token-file", "", "a file holding the Cloudflare API token, or - to read it from stdin "+
		"(never the token itself as an argument: it would land in your shell history)")
	enable.Flags().String("vpn-range", "", "where NetBird gives peers their addresses (default 100.64.0.0/10)")
	disable := &cobra.Command{Use: "disable", Short: "Switch VPN mode off; the domain and token are kept for next time",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("vpn disable", 0, func(*cobra.Command, []string) error { return a.vpn.Disable() }))}
	check := &cobra.Command{Use: "status", Short: "Check every VPN name: a public-CA certificate, and kept out of public DNS",
		Args: cobra.NoArgs, RunE: a.inRepo(status)}
	join := &cobra.Command{Use: "join", Short: "Give this server a new place on the VPN (after its client lost its identity or was removed in NetBird)",
		Args: cobra.NoArgs, RunE: a.inRepo(a.locked("vpn join", 0, func(c *cobra.Command, _ []string) error {
			return a.confirmed(c, a.access.Rejoin)
		}))}
	join.Flags().String("confirm", "", "the name to type for a step that deletes or replaces something")
	cmd.AddCommand(enable, disable, check, join)
	return cmd
}

func (a *app) runVPNEnable(cmd *cobra.Command, _ []string) error {
	f := cmd.Flags()
	var o vpn.EnableOptions
	o.AppDomain, _ = f.GetString("app-domain")
	o.VPNRange, _ = f.GetString("vpn-range")
	if path, _ := f.GetString("token-file"); path != "" {
		var b []byte
		var err error
		if path == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(path)
		}
		if err != nil {
			return fmt.Errorf("--token-file: %w", err)
		}
		o.Token = string(b)
	}
	return a.vpn.Enable(o)
}
