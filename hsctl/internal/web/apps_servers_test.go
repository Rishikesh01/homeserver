//go:build integration

package web_test

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// TestAppsMadeServers: a server for apps is made at a provider from the Apps page, for a provider
// that can, with its keys stored, in one of its regions; one hsctl made is deleted there — only
// once its name is typed, and never while something of an app is on it — and never just removed.
func TestAppsMadeServers(t *testing.T) {
	itest.NeedDocker(t)
	repo := configured(t)
	if _, err := provider.Load(provider.Dir(repo.Root), "aws"); err != nil {
		t.Fatalf("the checkout has no AWS provider: %v", err)
	}
	// AWS's keys are stored; DigitalOcean's aren't.
	itest.WriteFile(t, repo.Path("infra", "state", "aws"), "keys.env", "AWS_ACCESS_KEY_ID='AKIAEXAMPLE'\nAWS_SECRET_ACCESS_KEY='secret'\n")
	d := newDash(t, repo, nil)
	d.login()
	jr := &fakeJobs{}
	d.s.Jobs = jr
	media := server("media", "admin", "203.0.113.20", 0, "vaultwarden runs there")
	media.Made = &relocate.Made{Provider: "aws", Region: "eu-central-1", Name: "homeserver-apps-media"}
	spare := server("spare", "admin", "203.0.113.21", 0)
	spare.Made = &relocate.Made{Provider: "aws", Region: "eu-central-1", Name: "homeserver-apps-spare"}
	d.s.Move = &fakeMover{servers: []relocate.ServerStatus{server("nas", "ops", "nas.example.net", 0), media, spare}, on: "media"}

	// Remote access isn't even set up: a server can be made all the same (NetBird Cloud or not).
	_, page := d.get("/admin/apps")
	for _, want := range []string{"Make a server for apps at a VPS provider", `action="/admin/apps/server/create"`,
		`value="aws"`, `value="eu-central-1" data-p="aws"`, `data-p="aws" data-d="1"`, "DigitalOcean", "(keys missing)",
		"made at aws eu-central-1", `action="/admin/apps/server/destroy"`, `id="mkregiontext"`,
		"It can't be deleted yet. It still holds: vaultwarden runs there", `aria-label="Type spare to confirm"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// No force, and no form to delete a server that holds something of an app.
	if strings.Contains(page, `name="force"`) || strings.Contains(page, `aria-label="Type media to confirm"`) {
		t.Error("a server with an app on it can be deleted from the page")
	}
	// A made server has no Remove button: forgetting it would leave it running.
	if strings.Contains(page, `data-body="name=media" data-reload="1" data-ok="Remove media"`) {
		t.Error("a made server can be removed instead of deleted")
	}

	const create, destroy = "/admin/apps/server/create", "/admin/apps/server/destroy"
	ok := url.Values{"name": {"media2"}, "provider": {"aws"}, "region": {"eu-central-1"}}
	with := func(k, v string) url.Values {
		f := url.Values{}
		for kk, vv := range ok {
			f[kk] = vv
		}
		f.Set(k, v)
		return f
	}
	for _, c := range []struct {
		name, path string
		form       url.Values
		want       int
		say        string
	}{
		{"create: no name", create, with("name", ""), 400, "a server's name is"},
		{"create: a name that is a flag", create, with("name", "--force"), 400, "a server's name is"},
		{"create: the VPS's name", create, with("name", "vps"), 400, "is taken"},
		{"create: an unknown provider", create, with("provider", "moon"), 400, "Choose a provider"},
		{"create: a provider that is a flag", create, with("provider", "--plan"), 400, "Choose a provider"},
		{"create: a provider without its keys", create, url.Values{"name": {"media2"}, "provider": {"digitalocean"}, "region": {"fra1"}}, 400, "keys aren't stored"},
		{"create: another provider's region", create, with("region", "fra1"), 400, "Choose one of AWS"},
		{"create: a region that is a flag", create, with("region", "--plan=x"), 400, "Choose one of AWS"},
		{"create: another provider's plan", create, with("plan", "s-1vcpu-2gb"), 400, "Choose one of AWS"},

		{"destroy: no name", destroy, url.Values{"confirm": {""}}, 400, "isn't a server's name"},
		{"destroy: a machine hsctl didn't make", destroy, url.Values{"name": {"nas"}, "confirm": {"nas"}}, 400, "didn't make a server called nas"},
		{"destroy: nothing typed", destroy, url.Values{"name": {"media"}}, 403, "Type media to confirm"},
		{"destroy: the wrong name", destroy, url.Values{"name": {"media"}, "confirm": {"nas"}}, 403, "nothing was deleted"},
		{"destroy: the name and a flag", destroy, url.Values{"name": {"media"}, "confirm": {"media --force"}}, 403, "nothing was deleted"},
		{"destroy: an app is on it", destroy, url.Values{"name": {"media"}, "confirm": {"media"}}, 409, "media still holds: vaultwarden runs there"},
		{"destroy: an app is on it, forced", destroy, url.Values{"name": {"media"}, "confirm": {"media"}, "force": {"1"}}, 409, "nothing was deleted"},
	} {
		resp, body := d.post(c.path, c.form)
		if resp.StatusCode != c.want || !strings.Contains(body, c.say) {
			t.Errorf("%s: %d %q, want %d saying %q", c.name, resp.StatusCode, strings.TrimSpace(body), c.want, c.say)
		}
	}
	if len(jr.started) != 0 {
		t.Fatalf("a refused form started a job: %+v", jr.started)
	}

	for _, c := range []struct {
		name, path  string
		form        url.Values
		slug, title string
		args        []string
	}{
		{"create, on the default plan", create, ok, "server-create", "Make the server media2 at AWS Lightsail",
			[]string{"server", "create", "media2", "--provider", "aws", "--region", "eu-central-1"}},
		{"create, on a plan chosen", create, with("plan", "small_3_0"), "server-create", "Make the server media2 at AWS Lightsail",
			[]string{"server", "create", "media2", "--provider", "aws", "--region", "eu-central-1", "--plan", "small_3_0"}},
		{"destroy", destroy, url.Values{"name": {"spare"}, "confirm": {" spare\n"}}, "server-destroy", "Delete the server spare",
			[]string{"server", "destroy", "spare", "--confirm", "spare"}},
	} {
		before := len(jr.started)
		d.startJob(c.path, c.form)
		if len(jr.started) != before+1 {
			t.Fatalf("%s: %d jobs started", c.name, len(jr.started)-before)
		}
		got := jr.started[before]
		if got.slug != c.slug || got.title != c.title || !slices.Equal(got.args, c.args) {
			t.Errorf("%s: started %q %q %q\nwant %q %q %q", c.name, got.slug, got.title, got.args, c.slug, c.title, c.args)
		}
	}
}
