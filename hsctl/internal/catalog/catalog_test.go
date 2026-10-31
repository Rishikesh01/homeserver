//go:build integration

package catalog_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/catalog"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
)

// TestLoad: the tiles come from services.json, falling back to the built-in ones when it's missing,
// broken or empty — and the repo's own services.json parses, with every tile tied to a folder.
func TestLoad(t *testing.T) {
	cases := []struct {
		name, content string // "" = no file
		wantKeys      []string
	}{
		{"no file", "", []string{"vault", "cloud", "pihole"}},
		{"broken json", "[{", []string{"vault", "cloud", "pihole"}},
		{"empty list", "[]", []string{"vault", "cloud", "pihole"}},
		{"custom", `[{"key":"pdf","name":"PDF tools","icon":"x","desc":"d","https_port":8446,"dir":"stirling"}]`, []string{"pdf"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "services.json")
			if tc.content != "" {
				itest.WriteFile(t, filepath.Dir(p), "services.json", tc.content)
			}
			tiles := catalog.Load(p)
			var keys []string
			for _, tl := range tiles {
				keys = append(keys, tl.Key)
			}
			if len(keys) != len(tc.wantKeys) {
				t.Fatalf("keys = %v, want %v", keys, tc.wantKeys)
			}
			for i := range keys {
				if keys[i] != tc.wantKeys[i] {
					t.Fatalf("keys = %v, want %v", keys, tc.wantKeys)
				}
			}
		})
	}
	real := catalog.Load(filepath.Join(itest.SourceRoot(t), "services.json"))
	if len(real) < 3 {
		t.Fatalf("the repo's services.json didn't load: %v", real)
	}
	for _, tl := range real {
		if tl.Dir == "" || tl.HTTPSPort == 0 || tl.Name == "" {
			t.Errorf("incomplete tile in services.json: %+v", tl)
		}
	}
}

// TestURL: each tile links to Caddy's HTTPS port for it on the LAN, and to its own name under the
// app domain in VPN mode — plus its path either way.
func TestURL(t *testing.T) {
	cases := []struct {
		tile    catalog.Tile
		ip      string
		want    string
		wantVPN string // under home.example.com
	}{
		{catalog.Tile{Key: "vault", HTTPSPort: 8443}, "192.168.1.10", "https://192.168.1.10:8443", "https://vault.home.example.com"},
		{catalog.Tile{Key: "pihole", HTTPSPort: 8445, Path: "/admin"}, "10.0.0.5", "https://10.0.0.5:8445/admin", "https://pihole.home.example.com/admin"},
	}
	for _, tc := range cases {
		if got := tc.tile.URL(tc.ip); got != tc.want {
			t.Errorf("URL = %s, want %s", got, tc.want)
		}
		if got := tc.tile.DomainURL("home.example.com"); got != tc.wantVPN {
			t.Errorf("DomainURL = %s, want %s", got, tc.wantVPN)
		}
	}
}

// TestVPNNames: every tile the repo ships has a name in VPN mode — the VPN sites (caddy/vpn.caddy)
// route its key — so no app is left without a link over the VPN.
func TestVPNNames(t *testing.T) {
	root := itest.SourceRoot(t)
	sites := itest.ReadFile(filepath.Join(root, "caddy", "vpn.caddy"))
	for _, h := range layout.VPNHosts {
		if !strings.Contains(sites, "@"+h+" host "+h+".{$APP_DOMAIN}") {
			t.Errorf("caddy/vpn.caddy doesn't route %s.", h)
		}
	}
	for _, tl := range catalog.Load(filepath.Join(root, "services.json")) {
		if !slices.Contains(layout.VPNHosts, tl.Key) {
			t.Errorf("tile %q has no VPN name (layout.VPNHosts, caddy/vpn.caddy)", tl.Key)
		}
	}
}
