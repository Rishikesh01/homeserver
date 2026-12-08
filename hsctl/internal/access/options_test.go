//go:build integration

package access_test

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// mineLive is a "live" part for the provider addMine adds: it says how to ask for its regions, and
// has no way to ask for its plans.
const mineLive = `{"regions":{"url":"https://api.mine.test/regions","auth":{"type":"bearer","token":"MINE_TOKEN"},"items":"regions","id":"slug"}}`

// addMine adds a provider of the operator's own, "mine", with one key and the given "live" part
// ("" for none), and stores its key.
func addMine(t *testing.T, s *access.Service, live string) {
	t.Helper()
	manifest := `{"name":"Mine","keys":[{"env":"MINE_TOKEN","label":"Token"}],"server":"mine_server",
"regions":[{"id":"here1"}],"plans":[{"id":"tiny"}]`
	if live != "" {
		manifest += `,"live":` + live
	}
	if _, err := s.AddProvider("mine", map[string][]byte{"provider.json": []byte(manifest + "}"), "main.tf": []byte(mineTF)}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToken("mine", "tok"); err != nil {
		t.Fatal(err)
	}
}

func optionIDs(opts []provider.Option) string {
	var out []string
	for _, o := range opts {
		out = append(out, o.ID)
	}
	return strings.Join(out, " ")
}

func providerStatus(t *testing.T, s *access.Service, id string) access.ProviderStatus {
	t.Helper()
	for _, p := range s.Providers() {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("no provider %s in the list", id)
	return access.ProviderStatus{}
}

// TestRefreshProvider: asking a provider what it offers keeps whatever part of the answer came
// back. The half that couldn't be asked keeps its last list, the reason is kept for the dashboard
// until the next try that works, and the list's date only moves when something new arrived.
func TestRefreshProvider(t *testing.T) {
	// What the provider said last time, long ago.
	const last = `{"at":"2020-01-01T00:00:00Z","regions":[{"id":"old1"}],"plans":[{"id":"oldplan"}],"error":"an earlier failure"}`
	then := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	down := errors.New("503 Service Unavailable")
	for _, c := range []struct {
		name                 string
		id                   string
		live                 string // for "mine"
		noKeys, noList       bool
		fail                 []string // the questions that fail
		wantErr              []string
		notErr               string
		wantRegions, wantPls string
		wantFresh            bool // the list's date is now
		wantAsked            int
	}{
		{name: "both answer", id: "digitalocean", wantRegions: "fra1 new1", wantPls: "s-new", wantFresh: true, wantAsked: 2},
		{name: "only the regions fail", id: "digitalocean", fail: []string{"digitalocean/regions"},
			wantErr: []string{"DigitalOcean's regions couldn't be listed: 503 Service Unavailable"}, notErr: "plans",
			wantRegions: "old1", wantPls: "s-new", wantFresh: true, wantAsked: 2},
		{name: "only the plans fail", id: "digitalocean", fail: []string{"digitalocean/sizes"},
			wantErr: []string{"DigitalOcean's plans couldn't be listed: 503 Service Unavailable"}, notErr: "regions",
			wantRegions: "fra1 new1", wantPls: "oldplan", wantFresh: true, wantAsked: 2},
		{name: "both fail", id: "digitalocean", fail: []string{"digitalocean/regions", "digitalocean/sizes"},
			wantErr:     []string{"DigitalOcean's regions couldn't be listed", "DigitalOcean's plans couldn't be listed"},
			wantRegions: "old1", wantPls: "oldplan", wantAsked: 2},
		{name: "nothing was ever listed and nothing answers", id: "digitalocean", noList: true, fail: []string{"digitalocean/regions", "digitalocean/sizes"},
			wantErr: []string{"regions couldn't be listed"}, wantRegions: "fra1 ams3 lon1", wantPls: "s-1vcpu-2gb", wantAsked: 2},
		// A provider that only says how to ask for its regions: its plans stay the manifest's.
		{name: "regions only, answered", id: "mine", live: mineLive, wantRegions: "new1", wantPls: "tiny", wantFresh: true, wantAsked: 1},
		{name: "regions only, failed", id: "mine", live: mineLive, fail: []string{"mine/regions"},
			wantErr: []string{"Mine's regions couldn't be listed"}, wantRegions: "old1", wantPls: "tiny", wantAsked: 1},
		// Nothing to ask with, or no way to ask: left alone, with the manifest's own lists.
		{name: "no way to ask", id: "mine", noList: true, wantRegions: "here1", wantPls: "tiny"},
		{name: "no keys yet", id: "digitalocean", noKeys: true, noList: true, wantRegions: "fra1 ams3 lon1", wantPls: "s-1vcpu-2gb"},
		{name: "no keys, an old list on file", id: "digitalocean", noKeys: true, wantRegions: "old1", wantPls: "oldplan"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, _ := setup(t)
			switch {
			case c.id == "mine":
				addMine(t, s, c.live)
			case !c.noKeys:
				if err := s.SetProviderKeys(c.id, map[string]string{"DIGITALOCEAN_TOKEN": doToken}); err != nil {
					t.Fatal(err)
				}
			}
			file := s.Repo.Path("infra", "state", c.id, "options.json")
			_ = os.Remove(file) // storing the keys asked once already
			if !c.noList {
				itest.WriteFile(t, s.Repo.Root, "infra/state/"+c.id+"/options.json", last)
			}
			w.lists["digitalocean/regions"] = []provider.Option{{ID: "fra1"}, {ID: "new1"}}
			w.lists["digitalocean/sizes"] = []provider.Option{{ID: "s-new"}}
			w.lists["mine/regions"] = []provider.Option{{ID: "new1"}}
			for _, q := range c.fail {
				w.askFail[q] = down
			}
			asked := w.asked

			err := s.RefreshProvider(c.id)
			if (err == nil) != (len(c.wantErr) == 0) {
				t.Fatalf("RefreshProvider = %v, want errors %q", err, c.wantErr)
			}
			if w.asked-asked != c.wantAsked {
				t.Errorf("the provider was asked %d questions, want %d", w.asked-asked, c.wantAsked)
			}
			p := providerStatus(t, s, c.id)
			for _, want := range c.wantErr {
				if !strings.Contains(err.Error(), want) || !strings.Contains(p.ListErr, want) {
					t.Errorf("the failure %q is missing from the error (%v) or from what the dashboard shows (%q)", want, err, p.ListErr)
				}
			}
			if c.notErr != "" && strings.Contains(p.ListErr, c.notErr) {
				t.Errorf("the dashboard blames the %s, which were listed: %q", c.notErr, p.ListErr)
			}
			switch {
			case len(c.wantErr) == 0 && c.wantAsked > 0 && p.ListErr != "":
				t.Errorf("an earlier failure is still shown after a try that worked: %q", p.ListErr)
			case c.wantAsked == 0 && !c.noList && p.ListErr != "an earlier failure":
				t.Errorf("a provider that wasn't asked had its list rewritten: error %q", p.ListErr)
			}
			if got := optionIDs(p.Regions); !strings.HasPrefix(got, c.wantRegions) {
				t.Errorf("regions = %q, want %q", got, c.wantRegions)
			}
			if got := optionIDs(p.Plans); !strings.HasPrefix(got, c.wantPls) {
				t.Errorf("plans = %q, want %q", got, c.wantPls)
			}
			switch {
			case c.wantFresh && time.Since(p.ListedAt) > time.Minute:
				t.Errorf("listed at %v, want now: something new came back", p.ListedAt)
			case !c.wantFresh && c.noList && !p.ListedAt.IsZero():
				t.Errorf("listed at %v, though the provider never listed anything", p.ListedAt)
			case !c.wantFresh && !c.noList && !p.ListedAt.Equal(then):
				t.Errorf("listed at %v, want the last answer's date kept (%v)", p.ListedAt, then)
			}
			if c.wantAsked == 0 && c.noList && fsutil.Exists(file) {
				t.Errorf("a list was saved for a provider that wasn't asked:\n%s", itest.ReadFile(file))
			}
			if c.wantAsked > 0 {
				if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0600 {
					t.Errorf("the saved list must be readable by its owner only: %v %v", fi, err)
				}
				if strings.Contains(itest.ReadFile(file), doToken) {
					t.Error("the saved list holds the provider's key")
				}
			}
		})
	}
	t.Run("a provider that isn't there", func(t *testing.T) {
		s, _, _ := setup(t)
		if err := s.RefreshProvider("moon"); err == nil || !strings.Contains(err.Error(), `no VPS provider "moon"`) {
			t.Errorf("RefreshProvider(moon) = %v", err)
		}
	})
}

// TestProviderKeyForms: a provider's keys are given in the order its manifest lists them or as
// NAME=value lines, checked against the manifest's patterns, and stored whole or not at all.
func TestProviderKeyForms(t *testing.T) {
	const (
		id     = "AKIA" + "ZZZZZZZZZZZZZZZZ"
		secret = "abcdefghijklmnopqrstuvwxyz0123456789/+==" // AWS's secrets may end in =
	)
	for _, c := range []struct {
		name, tok, value string
		want             map[string]string // what's stored afterwards
		wantErr          string
	}{
		{name: "in order, a space between", tok: "aws", value: id + " " + secret,
			want: map[string]string{"AWS_ACCESS_KEY_ID": id, "AWS_SECRET_ACCESS_KEY": secret}},
		{name: "in order, tabs and blank lines around", tok: "aws", value: "\n\t" + id + "\n\n  " + secret + "  \n",
			want: map[string]string{"AWS_ACCESS_KEY_ID": id, "AWS_SECRET_ACCESS_KEY": secret}},
		{name: "by name, in the other order", tok: "aws", value: "AWS_SECRET_ACCESS_KEY=" + secret + "\nAWS_ACCESS_KEY_ID=" + id,
			want: map[string]string{"AWS_ACCESS_KEY_ID": id, "AWS_SECRET_ACCESS_KEY": secret}},
		{name: "by name, quoted and spaced as in a .env file", tok: "aws", value: "AWS_ACCESS_KEY_ID = \"" + id + "\"\r\nAWS_SECRET_ACCESS_KEY='" + secret + "'\r\n",
			want: map[string]string{"AWS_ACCESS_KEY_ID": id, "AWS_SECRET_ACCESS_KEY": secret}},
		{name: "by name, with a line that isn't the provider's", tok: "aws", value: "AWS_ACCESS_KEY_ID=" + id + "\nAWS_REGION=eu-central-1\nAWS_SECRET_ACCESS_KEY=" + secret,
			want: map[string]string{"AWS_ACCESS_KEY_ID": id, "AWS_SECRET_ACCESS_KEY": secret}},
		{name: "one key by name", tok: "digitalocean", value: "DIGITALOCEAN_TOKEN=" + doToken, want: map[string]string{"DIGITALOCEAN_TOKEN": doToken}},
		{name: "one key as it is", tok: "digitalocean", value: doToken, want: map[string]string{"DIGITALOCEAN_TOKEN": doToken}},
		{name: "too few values", tok: "aws", value: id,
			wantErr: "AWS Lightsail takes 2 value(s), in this order, separated by a space or a line break: access key id, secret access key"},
		{name: "too many values", tok: "aws", value: id + " " + secret + " extra", wantErr: "takes 2 value(s)"},
		{name: "two values for one key", tok: "digitalocean", value: doToken + " " + doToken, wantErr: "DigitalOcean takes 1 value(s)"},
		{name: "nothing", tok: "aws", value: "  \n", wantErr: "takes 2 value(s)"},
		{name: "by name, one missing", tok: "aws", value: "AWS_ACCESS_KEY_ID=" + id, wantErr: "AWS Lightsail's secret access key is missing"},
		{name: "by name, one empty", tok: "aws", value: "AWS_ACCESS_KEY_ID=" + id + "\nAWS_SECRET_ACCESS_KEY=", wantErr: "secret access key is missing"},
		{name: "the two swapped", tok: "aws", value: secret + " " + id, wantErr: "doesn't look like AWS Lightsail's access key id (AKIA…)"},
		{name: "a name that isn't the provider's first", tok: "aws", value: "AWS_REGION=eu-central-1\nAWS_ACCESS_KEY_ID=" + id, wantErr: "doesn't look like AWS Lightsail's access key id"},
		{name: "a quote in a value", tok: "mine", value: "to'k", wantErr: "holds a quote or a line break"},
		{name: "an unknown provider", tok: "moon", value: "x", wantErr: `unknown token "moon"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := setup(t)
			addMine(t, s, "")
			file := s.Repo.Path("infra", "state", c.tok, "keys.env")
			before := itest.ReadFile(file)
			prov, _ := provider.Load(provider.Dir(s.Repo.Root), c.tok)
			err := s.SetToken(access.Token(c.tok), c.value)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("SetToken = %v, want an error with %q", err, c.wantErr)
				}
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), doToken) {
					t.Errorf("the error repeats the key: %v", err)
				}
				if got := itest.ReadFile(file); got != before {
					t.Errorf("refused keys changed what's stored:\n%s", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			kv, err := envfile.Read(file)
			if err != nil || len(kv) != len(c.want) {
				t.Fatalf("%s = %v, %v; want exactly %v", file, kv, err, c.want)
			}
			for k, v := range c.want {
				if kv[k] != v {
					t.Errorf("%s = %q, want %q", k, kv[k], v)
				}
			}
			if !s.HasProviderKeys(prov) {
				t.Error("HasProviderKeys = false after the keys were stored")
			}
			if kv := infraEnv(t, s.Repo); kv["AWS_SECRET_ACCESS_KEY"] != "" || kv["DIGITALOCEAN_TOKEN"] != "" {
				t.Errorf("a provider's keys reached infra/.env, which every root reads: %v", kv)
			}
		})
	}
}

// TestHasProviderKeys: a provider has its keys when every one its manifest lists is stored.
func TestHasProviderKeys(t *testing.T) {
	s, _, _ := setup(t)
	aws, err := provider.Load(provider.Dir(s.Repo.Root), "aws")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		keys string // infra/state/aws/keys.env; "-" for no file
		prov provider.Provider
		want bool
	}{
		{"both stored", "AWS_ACCESS_KEY_ID='a'\nAWS_SECRET_ACCESS_KEY='b'\n", aws, true},
		{"one stored", "AWS_ACCESS_KEY_ID='a'\n", aws, false},
		{"one empty", "AWS_ACCESS_KEY_ID='a'\nAWS_SECRET_ACCESS_KEY=''\n", aws, false},
		{"another provider's", "DIGITALOCEAN_TOKEN='x'\n", aws, false},
		{"no file", "-", aws, false},
		// Nothing to check isn't the same as everything being there.
		{"a provider that lists no keys", "AWS_ACCESS_KEY_ID='a'\n", provider.Provider{ID: "aws"}, false},
	} {
		file := s.Repo.Path("infra", "state", "aws", "keys.env")
		_ = os.Remove(file)
		if c.keys != "-" {
			itest.WriteFile(t, s.Repo.Root, "infra/state/aws/keys.env", c.keys)
		}
		if got := s.HasProviderKeys(c.prov); got != c.want {
			t.Errorf("%s: HasProviderKeys = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestProviderChanges: what adding and removing a provider of your own refuse. The code that
// manages a standing server is never changed or removed under it.
func TestProviderChanges(t *testing.T) {
	files := map[string][]byte{"provider.json": []byte(`{"name":"Mine Two","keys":[{"env":"MINE_TOKEN","label":"Token"}],"server":"mine_server"}`),
		"main.tf": []byte(mineTF)}
	for _, c := range []struct {
		name     string
		standing string // a provider whose server stands
		run      func(*access.Service) error
		want     string // "" when it goes through
		wantName string // the provider's name afterwards, "" when it's gone
	}{
		{name: "add one that's there", run: func(s *access.Service) error { _, err := s.AddProvider("mine", files, false); return err },
			want: "already a provider called mine", wantName: "Mine"},
		{name: "replace one that's there", run: func(s *access.Service) error { _, err := s.AddProvider("mine", files, true); return err },
			wantName: "Mine Two"},
		{name: "replace one whose server stands", standing: "mine",
			run:  func(s *access.Service) error { _, err := s.AddProvider("mine", files, true); return err },
			want: "delete it before changing the code that manages it: hsctl infra destroy mine", wantName: "Mine"},
		{name: "add under the name of one of hsctl's own roots", run: func(s *access.Service) error { _, err := s.AddProvider("dns", files, false); return err },
			want: `"dns" is taken`, wantName: "Mine"},
		{name: "add under a name that is a path", run: func(s *access.Service) error { _, err := s.AddProvider("../x", files, false); return err },
			want: "a provider's name is", wantName: "Mine"},
		{name: "add under a name that's taken by hsctl's state", run: func(s *access.Service) error { _, err := s.AddProvider("ssh", files, false); return err },
			want: `"ssh" is taken`, wantName: "Mine"},
		{name: "remove", run: func(s *access.Service) error { return s.RemoveProvider("mine") }},
		{name: "remove one whose server stands", standing: "mine", run: func(s *access.Service) error { return s.RemoveProvider("mine") },
			want: "delete it first: hsctl infra destroy mine", wantName: "Mine"},
		{name: "remove one that isn't there", run: func(s *access.Service) error { return s.RemoveProvider("ghost") },
			want: "no provider called ghost", wantName: "Mine"},
		{name: "remove a path", run: func(s *access.Service) error { return s.RemoveProvider("../caddy") },
			want: "a provider's name is", wantName: "Mine"},
		{name: "remove one that comes with hsctl", run: func(s *access.Service) error { return s.RemoveProvider("aws") },
			want: "comes with hsctl and can't be removed", wantName: "Mine"},
		{name: "remove one that comes with hsctl and whose server stands", standing: "aws", run: func(s *access.Service) error { return s.RemoveProvider("aws") },
			want: "hsctl infra destroy aws", wantName: "Mine"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, w, _ := setup(t)
			addMine(t, s, "")
			if c.standing != "" {
				w.applied[infra.Root(c.standing)] = map[string]any{}
			}
			err := c.run(s)
			if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("= %v, want %q", err, c.want)
			}
			p, loadErr := provider.Load(provider.Dir(s.Repo.Root), "mine")
			keys := fsutil.Exists(s.Repo.Path("infra", "state", "mine", "keys.env"))
			if c.wantName == "" {
				if loadErr == nil || keys {
					t.Errorf("the removed provider is still there (code: %v, keys: %v)", loadErr == nil, keys)
				}
			} else if loadErr != nil || p.Name != c.wantName || !keys {
				t.Errorf("the provider is now %q (%v), its keys stored: %v; want %q with its keys", p.Name, loadErr, keys, c.wantName)
			}
			for _, id := range []string{"aws", "digitalocean"} {
				if !fsutil.Exists(s.Repo.Path("infra", "providers", id, "main.tf")) {
					t.Errorf("%s, which comes with hsctl, is gone", id)
				}
			}
			if !fsutil.Exists(s.Repo.Path("caddy", "docker-compose.yml")) {
				t.Error("something outside infra/providers was deleted")
			}
		})
	}
}
