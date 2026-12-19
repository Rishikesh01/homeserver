//go:build integration

package access_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/access"
	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
)

// TestAppServers: a server for apps is made at a provider with its own state and the role "apps",
// whatever runs the control plane (here: nothing yet), and waited for over SSH; it is recorded as
// soon as it stands; it is torn down by its own root; and its provider's code stays while it does.
func TestAppServers(t *testing.T) {
	s, w, _ := setup(t)
	root := infra.ServerRoot("aws", "media")
	var recorded []access.MadeServer
	record := func(m access.MadeServer) error { recorded = append(recorded, m); return nil }
	free := func(string) error { return nil }
	o := access.AppServerOptions{Name: "media", Provider: "aws", Region: "eu-central-1"}

	for _, c := range []struct {
		name string
		o    access.AppServerOptions
		want string
	}{
		{"no region", access.AppServerOptions{Name: "media", Provider: "aws"}, "which of AWS"},
		{"a region the provider hasn't", access.AppServerOptions{Name: "media", Provider: "aws", Region: "mars-1"}, "isn't one of"},
		{"no keys for the provider", access.AppServerOptions{Name: "media", Provider: "digitalocean", Region: "fra1"}, "the keys for DigitalOcean"},
		{"an unknown provider", access.AppServerOptions{Name: "media", Provider: "moon", Region: "x"}, `no VPS provider "moon"`},
	} {
		if _, err := s.CreateAppServer(c.o, free, record); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// A provider of your own that doesn't say it can make one.
	addMine(t, s, "")
	if _, err := s.CreateAppServer(access.AppServerOptions{Name: "media", Provider: "mine", Region: "here1"}, free, record); err == nil ||
		!strings.Contains(err.Error(), `"app_servers": true`) {
		t.Errorf("a provider without app_servers: %v", err)
	}
	if len(w.log) != 0 && slices.ContainsFunc(w.log, func(l string) bool { return strings.HasPrefix(l, "plan") }) {
		t.Fatalf("something was planned before a refusal: %v", w.log)
	}

	m, err := s.CreateAppServer(o, free, record)
	if err != nil {
		t.Fatal(err)
	}
	vars := w.applied[root]
	if vars["role"] != "apps" || vars["name"] != "homeserver-apps-media" || vars["region"] != "eu-central-1" || vars["plan"] != "small_3_0" {
		t.Errorf("made with %v", vars)
	}
	if from, _ := vars["ssh_from"].([]any); len(from) != 1 || from[0] != homeIP+"/32" {
		t.Errorf("SSH is open to %v, want this line only", vars["ssh_from"])
	}
	if w.Applied("aws") {
		t.Error("the control plane's root was touched")
	}
	if m != (access.MadeServer{IP: mediaIP, User: "admin", Name: "homeserver-apps-media", SSHFrom: homeIP}) {
		t.Errorf("made %+v", m)
	}
	if len(recorded) != 1 || recorded[0] != m {
		t.Errorf("recorded %+v", recorded)
	}
	if i, j := w.index("apply "+string(root)), w.index("ssh admin@"+mediaIP); i < 0 || j < i {
		t.Errorf("not waited for over SSH after it was made:\n%s", strings.Join(w.log, "\n"))
	}
	if got := s.AppServerProvider("media"); got != "aws" {
		t.Errorf("AppServerProvider = %q", got)
	}

	// Made again: the same server, brought up to date; a server that would be replaced while
	// something is on it is not.
	w.losses[root] = []infra.Change{{Address: "aws_lightsail_instance.control_plane", Type: "aws_lightsail_instance", Action: infra.Replace,
		Before: map[string]any{"name": "homeserver-apps-media"}}}
	busy := func(ip string) error {
		if ip != mediaIP {
			t.Errorf("busy asked about %q", ip)
		}
		return errors.New("vaultwarden runs there")
	}
	if _, err := s.CreateAppServer(o, busy, record); err == nil || !strings.Contains(err.Error(), "vaultwarden runs there") {
		t.Errorf("replacing a busy server: %v", err)
	}

	// The provider's code stays while a server of it stands.
	s.AppServersAt = func(id string) []string {
		if id == "aws" || id == "mine" {
			return []string{"media"}
		}
		return nil
	}
	if err := s.RemoveProvider("mine"); err == nil || !strings.Contains(err.Error(), "hsctl server destroy media") {
		t.Errorf("removing a provider with a server for apps: %v", err)
	}
	// So does it while a server whose making broke off before it was recorded stands by its state.
	s.AppServersAt = func(string) []string { return nil }
	half := infra.ServerRoot("mine", "half")
	itest.WriteFile(t, w.repo.Path("infra", "state", "servers", "mine", "half"), "terraform.tfstate", "{}")
	w.applied[half] = map[string]any{"name": "homeserver-apps-half"}
	if err := s.RemoveProvider("mine"); err == nil || !strings.Contains(err.Error(), "hsctl server destroy half") {
		t.Errorf("removing a provider with an unrecorded server for apps: %v", err)
	}
	if !s.AppServerState("mine", "half") || s.AppServerState("mine", "gone") {
		t.Error("AppServerState doesn't go by the state on this box")
	}
	delete(w.applied, half)
	if err := s.RemoveProvider("mine"); err != nil {
		t.Errorf("removing a provider whose server for apps was deleted: %v", err)
	}

	// Torn down by its own root, with its name at the provider typed.
	lines, want, ok, err := s.PlanDestroyAppServer("aws", "media")
	if err != nil || !ok || want == "" || len(lines) == 0 {
		t.Fatalf("PlanDestroyAppServer = %v, %q, %v, %v", lines, want, ok, err)
	}
	var ce *infra.ConfirmError
	if err := s.DestroyAppServer("aws", "media", "yes"); !errors.As(err, &ce) {
		t.Fatalf("deleted without its name: %v", err)
	}
	if err := s.DestroyAppServer("aws", "media", want); err != nil {
		t.Fatal(err)
	}
	if w.Applied(root) || s.AppServerProvider("media") != "" {
		t.Error("still standing after its teardown")
	}
	if _, _, ok, err := s.PlanDestroyAppServer("aws", "media"); ok || err != nil {
		t.Errorf("a server that is gone has a teardown: %v, %v", ok, err)
	}
}
