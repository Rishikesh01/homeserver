//go:build integration

package web_test

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
)

// standing is a Terraform state that holds a server; tornDown what Terraform leaves after
// everything in it was deleted.
const (
	standing = `{"version":4,"resources":[{"mode":"managed","type":"x_server","name":"control_plane","instances":[{}]}]}`
	tornDown = `{"version":4,"resources":[]}`
)

// place makes the checkout look as if the control plane ran at on (at provider prov, for a VPS),
// with state as hsctl's own record of its servers and its last move ("" for none), and a server
// standing at each of the providers named.
func place(t *testing.T, repo paths.Repo, on, prov, state string, servers ...string) {
	t.Helper()
	store := config.NewStore(repo, config.LocalHost{})
	c := store.Load()
	c.ControlPlane, c.AppDomain, c.NetBirdDomain, c.DNSZone = on, "home.example.com", "netbird.example.com", "example.com"
	c.VPSProvider, c.VPSRegion, c.VPSPlan = config.DefaultVPSProvider, "", ""
	if prov != "" {
		c.VPSProvider, c.VPSRegion = prov, map[string]string{"aws": "eu-west-1", "digitalocean": "ams3"}[prov]
	}
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	if state == "" {
		state = "{}"
	}
	itest.WriteFile(t, repo.Root, "infra/state/access.json", state)
	for _, id := range []string{"aws", "digitalocean", "hetzner"} {
		content := tornDown
		if slices.Contains(servers, id) {
			content = standing
		}
		itest.WriteFile(t, repo.Root, "infra/state/"+id+"/terraform.tfstate", content)
	}
}

var (
	moveSection = regexp.MustCompile(`(?s)<h2>Move the control plane</h2>.*?</section>`)
	oldSection  = regexp.MustCompile(`(?s)<h2>The old control plane is still there</h2>.*?</section>`)
	moveOption  = regexp.MustCompile(`<option value="([a-z0-9-]+)"( selected)?>([^<]*)</option>`)
	moveSelect  = regexp.MustCompile(`(?s)<select class="in" id="moveprov".*?</select>`)
	setupRadio  = regexp.MustCompile(`<input type="radio" name="provider" value="([a-z0-9-]+)" form="setup" data-name="[^"]*" data-cost="[^"]*"(?: data-standing="1")?( checked)?( disabled)?>`)
	providerRow = regexp.MustCompile(`(?s)<div class="item"><div class="lead"><b>[^<]*</b> <code>([a-z0-9-]+)</code>(.*?)</div>\s*(?:<form|</div>)`)
)

// TestRemoteMoveForm: the Remote access page offers exactly the moves hsctl would carry out from
// where the control plane is. While an old copy is kept the only move is back to it; a VPS's own
// provider is never a target; and the provider can't be changed by a setup while it's on a VPS.
func TestRemoteMoveForm(t *testing.T) {
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	// A provider of the operator's own, and a folder that isn't a usable one.
	itest.WriteFile(t, repo.Root, "infra/providers/hetzner/provider.json", `{"name":"Hetzner Cloud","keys":[{"env":"HCLOUD_TOKEN","label":"API token"}],
"regions":[{"id":"fsn1","name":"Falkenstein"}],"plans":[{"id":"cx22"}],"server":"hcloud_server"}`)
	itest.WriteFile(t, repo.Root, "infra/providers/hetzner/main.tf", hetznerTF)
	itest.WriteFile(t, repo.Root, "infra/providers/broken/provider.json", `{"name":"Broken Cloud"}`)
	itest.WriteFile(t, repo.Root, "infra/providers/broken/main.tf", "# nothing")
	// DigitalOcean's keys are stored, the others' aren't.
	itest.WriteFile(t, repo.Root, "infra/state/digitalocean/keys.env", "DIGITALOCEAN_TOKEN='dop_v1_"+strings.Repeat("0123456789abcdef", 4)+"'\n")

	const (
		aws   = `"aws":{"ip":"203.0.113.7","user":"admin","name":"family-vps","region":"eu-west-1","plan":"small_3_0"}`
		do    = `"digitalocean":{"ip":"203.0.113.8","user":"root","name":"homeserver-netbird","region":"ams3"}`
		moved = `"moved_at":"2026-12-01T10:00:00Z"`
	)
	for _, c := range []struct {
		name     string
		on, prov string
		state    string
		servers  []string

		wantMove bool     // the page has a "Move the control plane" section at all
		wantHome bool     // "Move to this server"
		wantTo   []string // the providers offered, as the list shows them; the selected one marked *
		wantBtn  string   // the VPS form's button
		regions  []string // the providers a region is asked for (a server that stands has its own)
		disabled []string // the setup form's provider cards that are switched off
		checked  string   // and the one it starts on: the provider the settings name
		inUse    []string // providers shown with "a server is standing here"
		wantOld  []string // what the old copy's panel says; none: there is no such panel
		notOld   []string
	}{
		{name: "not set up", checked: "aws"},
		{name: "NetBird Cloud", on: "cloud", checked: "aws"},
		{name: "on this server, nothing kept", on: "homeserver", wantMove: true,
			wantTo:  []string{"aws=AWS Lightsail (keys missing)", "*digitalocean=DigitalOcean", "hetzner=Hetzner Cloud (keys missing)"},
			wantBtn: "Move to a VPS", regions: []string{"aws", "digitalocean", "hetzner"}, checked: "aws"},
		{name: "on this server, the old VPS kept", on: "homeserver", state: `{"servers":{` + aws + `},"previous":"vps","previous_provider":"aws",` + moved + `}`,
			servers: []string{"aws"}, wantMove: true, wantTo: []string{"*aws=AWS Lightsail (the old server)"}, wantBtn: "Move to a VPS", checked: "aws",
			inUse:   []string{"aws"},
			wantOld: []string{"On the VPS at 203.0.113.7, stopped", "(1 Dec 2026, ", "The VPS keeps costing money", "Type <code>family-vps</code> to confirm", "the server and everything on it"}},
		{name: "on a VPS, nothing kept", on: "vps", prov: "aws", state: `{"servers":{` + aws + `}}`, servers: []string{"aws"},
			wantMove: true, wantHome: true, wantTo: []string{"*digitalocean=DigitalOcean", "hetzner=Hetzner Cloud (keys missing)"},
			wantBtn: "Move to this provider", regions: []string{"digitalocean", "hetzner"},
			disabled: []string{"digitalocean", "hetzner"}, checked: "aws", inUse: []string{"aws"}},
		{name: "on a VPS, the old copy on this server kept", on: "vps", prov: "aws", state: `{"servers":{` + aws + `},"previous":"homeserver",` + moved + `}`,
			servers: []string{"aws"}, wantMove: true, wantHome: true,
			disabled: []string{"digitalocean", "hetzner"}, checked: "aws", inUse: []string{"aws"},
			wantOld: []string{"On this server, stopped", "Type <code>homeserver</code> to confirm", "the stopped containers and their copy of the data"},
			notOld:  []string{"keeps costing money"}},
		{name: "on a VPS, the old VPS kept", on: "vps", prov: "digitalocean",
			state:   `{"servers":{` + aws + `,` + do + `},"previous":"vps","previous_provider":"aws",` + moved + `}`,
			servers: []string{"aws", "digitalocean"}, wantMove: true, wantTo: []string{"*aws=AWS Lightsail (the old server)"}, wantBtn: "Move to this provider",
			disabled: []string{"aws", "hetzner"}, checked: "digitalocean", inUse: []string{"aws", "digitalocean"},
			wantOld: []string{"On the VPS at 203.0.113.7", "Type <code>family-vps</code> to confirm"}},
		// A state file Terraform emptied at a teardown is no server.
		{name: "on a VPS whose server was torn down by hand", on: "vps", prov: "aws", state: `{"servers":{` + aws + `}}`,
			wantMove: true, wantHome: true, wantTo: []string{"*digitalocean=DigitalOcean", "hetzner=Hetzner Cloud (keys missing)"},
			wantBtn: "Move to this provider", regions: []string{"digitalocean", "hetzner"}, disabled: []string{"digitalocean", "hetzner"}, checked: "aws"},
	} {
		t.Run(c.name, func(t *testing.T) {
			place(t, repo, c.on, c.prov, c.state, c.servers...)
			resp, page := d.get("/admin/remote")
			if resp.StatusCode != 200 {
				t.Fatalf("the page = %d", resp.StatusCode)
			}
			move := moveSection.FindString(page)
			if (move != "") != c.wantMove {
				t.Fatalf("a section to move the control plane: %v, want %v", move != "", c.wantMove)
			}
			if got := strings.Contains(move, `name="to" value="homeserver"`) && strings.Contains(move, "Move to this server"); got != c.wantHome {
				t.Errorf("offers the move to this server: %v, want %v", got, c.wantHome)
			}
			var to []string
			for _, m := range moveOption.FindAllStringSubmatch(moveSelect.FindString(move), -1) {
				mark := ""
				if m[2] != "" {
					mark = "*"
				}
				to = append(to, mark+m[1]+"="+m[3])
			}
			if !slices.Equal(to, c.wantTo) {
				t.Errorf("providers to move to = %q\nwant %q", to, c.wantTo)
			}
			if got := strings.Contains(move, `name="to" value="vps"`); got != (len(c.wantTo) > 0) {
				t.Errorf("a form to move to a VPS: %v, though the providers to move to are %q", got, c.wantTo)
			}
			if c.wantBtn != "" && !strings.Contains(move, `<button class="btn">`+c.wantBtn+`</button>`) {
				t.Errorf("the VPS form's button isn't %q", c.wantBtn)
			}
			for _, id := range []string{"aws", "digitalocean", "hetzner", "broken"} {
				if got := strings.Contains(move, `id="mr-`+id+`"`); got != slices.Contains(c.regions, id) {
					t.Errorf("asks for a region at %s: %v, want %v", id, got, !got)
				}
			}
			if got := strings.Contains(move, "Only one old copy is kept"); got != (c.wantMove && len(c.wantOld) > 0) {
				t.Errorf("says that only one old copy is kept: %v", got)
			}

			// The setup form: every usable provider has a card; on a VPS only its own can be chosen.
			var cards, off []string
			checked := ""
			for _, m := range setupRadio.FindAllStringSubmatch(page, -1) {
				cards = append(cards, m[1])
				if m[2] != "" {
					checked = m[1]
				}
				if m[3] != "" {
					off = append(off, m[1])
				}
			}
			if !slices.Equal(cards, []string{"aws", "digitalocean", "hetzner"}) {
				t.Errorf("the setup form's providers = %v, want the three usable ones", cards)
			}
			if !slices.Equal(off, c.disabled) {
				t.Errorf("switched-off provider cards = %v, want %v", off, c.disabled)
			}
			if checked != c.checked {
				t.Errorf("the setup form starts on %q, want %q", checked, c.checked)
			}
			if got := strings.Contains(page, "The control plane runs at this provider. To have it at another"); got != (c.on == "vps") {
				t.Errorf("explains that changing the provider is a move: %v", got)
			}

			// The list of providers: where a server stands, and the folder that isn't one.
			var inUse []string
			rows := map[string]string{}
			for _, m := range providerRow.FindAllStringSubmatch(page, -1) {
				rows[m[1]] = m[2]
				if strings.Contains(m[2], "a server is standing here") {
					inUse = append(inUse, m[1])
				}
			}
			if !slices.Equal(inUse, c.inUse) {
				t.Errorf("providers shown with a standing server = %v, want %v", inUse, c.inUse)
			}
			if !strings.Contains(rows["broken"], "not usable") || !strings.Contains(rows["broken"], "&#34;keys&#34; is empty") ||
				!strings.Contains(rows["hetzner"], "yours") || !strings.Contains(rows["digitalocean"], "keys stored") || !strings.Contains(rows["aws"], "keys needed") {
				t.Errorf("the providers' list:\n%v", rows)
			}

			old := oldSection.FindString(page)
			if (old != "") != (len(c.wantOld) > 0) {
				t.Fatalf("a panel for the old control plane: %v, want %v", old != "", len(c.wantOld) > 0)
			}
			for _, want := range c.wantOld {
				if !strings.Contains(old, want) {
					t.Errorf("the old copy's panel lacks %q:\n%s", want, old)
				}
			}
			for _, not := range c.notOld {
				if strings.Contains(old, not) {
					t.Errorf("the old copy's panel says %q", not)
				}
			}
		})
	}
}

const hetznerTF = `terraform {
  backend "local" {}
}
variable "region" {}
variable "plan" {}
variable "name" {}
variable "ssh_public_key" {}
variable "ssh_from" {}
resource "hcloud_server" "control_plane" {}
output "ipv4" { value = "203.0.113.9" }
output "ssh_user" { value = "root" }
output "name" { value = var.name }
`

// TestRemoteForms: what the move and remove-old forms refuse before hsctl is started, and the
// arguments hsctl gets when they don't.
func TestRemoteForms(t *testing.T) {
	itest.Hsctl(t)
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	const oldVPS = `{"servers":{"aws":{"ip":"203.0.113.7","user":"admin","name":"family-vps","region":"eu-west-1"}},"previous":"vps","previous_provider":"aws"}`
	place(t, repo, "homeserver", "", oldVPS, "aws")

	t.Run("refused", func(t *testing.T) {
		for _, c := range []struct {
			name, path string
			form       url.Values
			want       int
			say        string
		}{
			{"move: nowhere", "/admin/remote/move", url.Values{}, 400, "Choose where to move"},
			{"move: to NetBird Cloud", "/admin/remote/move", url.Values{"to": {"cloud"}}, 400, "Choose where to move"},
			{"move: a place in capitals", "/admin/remote/move", url.Values{"to": {"VPS"}}, 400, "Choose where to move"},
			{"move: a place with a flag", "/admin/remote/move", url.Values{"to": {"vps --confirm x"}}, 400, "Choose where to move"},
			{"move: a provider that is a flag", "/admin/remote/move", url.Values{"to": {"vps"}, "provider": {"--confirm"}}, 400, "The value for provider"},
			{"move: a provider of two words", "/admin/remote/move", url.Values{"to": {"vps"}, "provider": {"aws --region x"}}, 400, "The value for provider"},
			{"move: a provider with a command", "/admin/remote/move", url.Values{"to": {"vps"}, "provider": {"aws;reboot"}}, 400, "The value for provider"},
			{"move: a provider that is a path", "/admin/remote/move", url.Values{"to": {"vps"}, "provider": {"../aws"}}, 400, "The value for provider"},
			{"move: a region of two words", "/admin/remote/move", url.Values{"to": {"vps"}, "provider": {"aws"}, "region": {"eu west"}}, 400, "The value for region"},
			{"move: a region with a substitution", "/admin/remote/move", url.Values{"to": {"vps"}, "region": {"$(id)"}}, 400, "The value for region"},
			{"move: a region with a line break", "/admin/remote/move", url.Values{"to": {"vps"}, "region": {"fra1\n--plan"}}, 400, "The value for region"},
			{"move: a plan that is a flag", "/admin/remote/move", url.Values{"to": {"vps"}, "region": {"fra1"}, "plan": {"-x"}}, 400, "The value for plan"},
			{"move: a confirmation of two words", "/admin/remote/move", url.Values{"to": {"homeserver"}, "confirm": {"family-vps --to vps"}}, 400, "The value for confirm"},
			{"remove-old: no name", "/admin/remote/remove-old", url.Values{}, 403, "Type family-vps to confirm"},
			{"remove-old: the name hsctl gives servers, not this one's", "/admin/remote/remove-old", url.Values{"confirm": {"homeserver-netbird"}}, 403, "nothing was deleted"},
			{"remove-old: the provider's name", "/admin/remote/remove-old", url.Values{"confirm": {"aws"}}, 403, "nothing was deleted"},
			{"remove-old: in capitals", "/admin/remote/remove-old", url.Values{"confirm": {"FAMILY-VPS"}}, 403, "nothing was deleted"},
			{"remove-old: the name and more", "/admin/remote/remove-old", url.Values{"confirm": {"family-vps --confirm x"}}, 403, "nothing was deleted"},
		} {
			resp, body := d.post(c.path, c.form)
			if resp.StatusCode != c.want || !strings.Contains(body, c.say) {
				t.Errorf("%s: %d %q, want %d saying %q", c.name, resp.StatusCode, strings.TrimSpace(body), c.want, c.say)
			}
		}
		// Opened as a page, each of them leads back to Remote access.
		for _, path := range []string{"/admin/remote/move", "/admin/remote/setup", "/admin/remote/remove-old", "/admin/remote/provider/add", "/admin/remote/provider/remove"} {
			if resp, _ := d.get(path); resp.StatusCode != 303 || resp.Header.Get("Location") != "/admin/remote" {
				t.Errorf("GET %s = %d to %q, want a redirect to the page", path, resp.StatusCode, resp.Header.Get("Location"))
			}
		}
		if busy := d.lock.Busy(); busy != "" {
			t.Errorf("a refused form started something: %s", busy)
		}
		if strings.Contains(d.log.String(), "job requested") || strings.Contains(d.log.String(), "removal requested") {
			t.Errorf("a refused form reached hsctl:\n%s", d.log.String())
		}
		if got := itest.ReadFile(repo.Path("infra", "state", "access.json")); got != oldVPS {
			t.Errorf("hsctl's state changed:\n%s", got)
		}
	})

	// What hsctl is started with. Each job stops at hsctl's own first check (no tokens are stored),
	// so nothing is created: its first line shows the arguments.
	for _, c := range []struct {
		name     string
		on, prov string
		state    string
		path     string
		form     url.Values
		title    string
		cmd      string
	}{
		{name: "to a VPS: the provider, region and plan", on: "homeserver", path: "/admin/remote/move",
			form:  url.Values{"to": {"vps"}, "provider": {" digitalocean "}, "region": {"fra1"}, "plan": {"s-1vcpu-2gb"}},
			title: "Move the control plane to a VPS", cmd: "controlplane move --to vps --provider digitalocean --region fra1 --plan s-1vcpu-2gb"},
		{name: "to a VPS: empty fields are left out", on: "homeserver", path: "/admin/remote/move",
			form:  url.Values{"to": {"vps"}, "provider": {"aws"}, "region": {""}, "plan": {" "}, "confirm": {""}},
			title: "Move the control plane to a VPS", cmd: "controlplane move --to vps --provider aws"},
		{name: "to this server: a VPS's fields aren't passed on", on: "vps", prov: "aws", path: "/admin/remote/move",
			form:  url.Values{"to": {"homeserver"}, "provider": {"digitalocean"}, "region": {"fra1"}, "plan": {"big"}, "confirm": {"family-vps"}},
			title: "Move the control plane to this server", cmd: "controlplane move --to homeserver --confirm family-vps"},
		{name: "from a VPS to another provider", on: "vps", prov: "aws", path: "/admin/remote/move",
			form:  url.Values{"to": {"vps"}, "provider": {"digitalocean"}, "region": {"ams3"}},
			title: "Move the control plane to another provider", cmd: "controlplane move --to vps --provider digitalocean --region ams3"},
		{name: "deleting the old VPS: its name as hsctl has it, however it was typed", on: "homeserver", state: oldVPS, path: "/admin/remote/remove-old",
			form:  url.Values{"confirm": {"  family-vps\n"}},
			title: "Delete the old control plane", cmd: "controlplane remove-old --confirm family-vps"},
	} {
		t.Run(c.name, func(t *testing.T) {
			servers := []string{}
			if c.prov != "" || c.state != "" {
				servers = append(servers, "aws")
			}
			state := c.state
			if state == "" && c.prov != "" {
				state = `{"servers":{"aws":{"ip":"203.0.113.7","user":"admin","name":"family-vps","region":"eu-west-1"}}}`
			}
			place(t, repo, c.on, c.prov, state, servers...)
			st := d.waitJob(d.startJob(c.path, c.form))
			if st.OK {
				t.Errorf("the job succeeded, though hsctl has no tokens to do it with:\n%s", st.Out)
			}
			if st.Title != c.title {
				t.Errorf("the job is called %q, want %q", st.Title, c.title)
			}
			if !strings.Contains(st.Out, "$ hsctl "+c.cmd+"\n") {
				t.Errorf("hsctl wasn't started as %q:\n%s", "$ hsctl "+c.cmd, st.Out)
			}
			if got := itest.ReadFile(repo.Path("infra", "state", "access.json")); got != state && !(state == "" && got == "{}") {
				t.Errorf("a job that stopped at hsctl's first check changed its state:\n%s", got)
			}
		})
	}
}

// TestRemoteUnfinishedSetup: a setup that never got to the end is said to be that, isn't offered
// a move (there is nothing to move), and leaves every place and provider to choose again. A
// server nothing uses is named with the way to delete it.
func TestRemoteUnfinishedSetup(t *testing.T) {
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	itest.WriteFile(t, repo.Root, "infra/state/digitalocean/keys.env", "DIGITALOCEAN_TOKEN='dop_v1_"+strings.Repeat("0123456789abcdef", 4)+"'\n")
	disabled := func(page string) (off []string) {
		for _, m := range setupRadio.FindAllStringSubmatch(page, -1) {
			if m[3] != "" {
				off = append(off, m[1])
			}
		}
		return off
	}

	place(t, repo, "vps", "aws", `{"unfinished":true}`, "aws")
	_, page := d.get("/admin/remote")
	for _, want := range []string{"Remote access is not set up yet", "choose another place for the control plane", "hsctl infra destroy aws", `data-standing="1" checked`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page of an unfinished setup lacks %q", want)
		}
	}
	if moveSection.MatchString(page) || len(disabled(page)) != 0 || strings.Contains(page, "nothing uses it") {
		t.Errorf("an unfinished setup is offered a move, has providers switched off (%v), or its own server called unused", disabled(page))
	}

	// Finished, the same place is a control plane to move, at a provider that can't be changed here.
	place(t, repo, "vps", "aws", `{}`, "aws")
	_, page = d.get("/admin/remote")
	if strings.Contains(page, "Remote access is not set up yet") || !moveSection.MatchString(page) || !slices.Equal(disabled(page), []string{"digitalocean"}) {
		t.Errorf("a finished setup: unfinished note %v, switched off %v", strings.Contains(page, "Remote access is not set up yet"), disabled(page))
	}

	// A server at a provider neither the control plane nor its old copy is at.
	place(t, repo, "homeserver", "", `{}`, "digitalocean")
	_, page = d.get("/admin/remote")
	if !strings.Contains(page, "A server hsctl made stands at digitalocean and nothing uses it") || !strings.Contains(page, "hsctl infra destroy digitalocean") {
		t.Error("the page doesn't name the server nothing uses")
	}
	if !strings.Contains(page, "shown again") && !strings.Contains(page, "hsctl secrets show") {
		t.Error("the page doesn't say where the owner login is shown again")
	}
}
