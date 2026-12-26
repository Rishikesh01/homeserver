//go:build integration

package web_test

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/config"
	"github.com/Rishikesh01/homeserver/hsctl/internal/docker"
	"github.com/Rishikesh01/homeserver/hsctl/internal/envfile"
	"github.com/Rishikesh01/homeserver/hsctl/internal/fsutil"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/paths"
	"github.com/Rishikesh01/homeserver/hsctl/internal/registry"
)

// TestCommands runs Command Center cards as background jobs of the real hsctl: the page gets a job
// to follow, a destructive card needs its confirmation token, and nothing starts while another
// operation holds the lock.
func TestCommands(t *testing.T) {
	itest.Hsctl(t)
	d := newDash(t, configured(t), nil)
	d.login()
	cases := []struct {
		name     string
		form     url.Values
		hold     bool
		wantCode int
		wantOut  []string
		wantOK   bool
	}{
		{"show status", url.Values{"slug": {"status"}}, false, 200, []string{"$ hsctl status", "no stack containers yet", "[done]"}, true},
		{"show logins", url.Values{"slug": {"secrets-show"}}, false, 200, []string{"Pi-hole admin:"}, true},
		{"unknown card", url.Values{"slug": {"rm-rf"}}, false, 404, nil, false},
		{"destructive without its token", url.Values{"slug": {"down-volumes"}}, false, 403, nil, false},
		{"another operation running", url.Values{"slug": {"status"}}, true, 409, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.hold {
				l, err := d.lock.Acquire("test holder", 0)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Release()
			}
			if tc.wantCode != 200 {
				if resp, body := d.post("/admin/run", tc.form); resp.StatusCode != tc.wantCode {
					t.Fatalf("= %d %s", resp.StatusCode, body)
				}
				return
			}
			st := d.waitJob(d.startJob("/admin/run", tc.form))
			if st.OK != tc.wantOK {
				t.Errorf("ok = %v\n%s", st.OK, st.Out)
			}
			for _, w := range tc.wantOut {
				if !strings.Contains(st.Out, w) {
					t.Errorf("output lacks %q:\n%s", w, st.Out)
				}
			}
		})
	}
	if resp, _ := d.get("/admin/run"); resp.StatusCode != 405 {
		t.Errorf("GET /admin/run = %d", resp.StatusCode)
	}
}

// TestApps switches an app off and on from the Apps page: validated before anything runs, then
// done by the real `hsctl apps` as a job.
func TestApps(t *testing.T) {
	itest.Hsctl(t)
	itest.NeedRoot(t)
	itest.NeedDocker(t)
	d := newDash(t, configured(t), nil)
	d.login()
	cases := []struct {
		name     string
		method   string
		form     url.Values
		wantCode int
		wantOut  string
		running  bool
	}{
		{"GET goes back to the page", "GET", nil, 303, "", false},
		{"not an app", "POST", url.Values{"app": {"../../etc"}, "action": {"disable"}}, 400, "", false},
		{"the proxy can't be switched", "POST", url.Values{"app": {"caddy"}, "action": {"disable"}}, 400, "", false},
		{"unknown action", "POST", url.Values{"app": {"stirling"}, "action": {"rm"}}, 400, "", false},
		{"switch on", "POST", url.Values{"app": {"imagetools"}, "action": {"enable"}}, 200, "imagetools is on.", true},
		{"switch off", "POST", url.Values{"app": {"imagetools"}, "action": {"disable"}}, 200, "imagetools is off.", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantCode != 200 {
				if resp, body := d.do(tc.method, "/admin/apps/toggle", tc.form, nil); resp.StatusCode != tc.wantCode {
					t.Fatalf("= %d %s", resp.StatusCode, body)
				}
				return
			}
			st := d.waitJob(d.startJob("/admin/apps/toggle", tc.form))
			if !st.OK || !strings.Contains(st.Out, tc.wantOut) {
				t.Fatalf("ok=%v\n%s", st.OK, st.Out)
			}
			if got := docker.New("").ContainerState("imagetools") == "running"; got != tc.running {
				t.Errorf("imagetools running = %v, want %v", got, tc.running)
			}
		})
	}
}

// TestUpdates checks a real stack against a real registry from the Updates page: a major release is
// flagged and left out of "apply all", the apply endpoint only takes what the last check found, and
// "apply all" runs the real `hsctl updates --apply` as a job.
func TestUpdates(t *testing.T) {
	itest.Hsctl(t)
	reg := itest.StartRegistry(t)
	itest.Pull(t, itest.Busybox)
	repo := configured(t)
	for app, tags := range map[string][2]string{"vaultwarden": {"1.0.0", "2.0.0"}, "it-tools": {"2024.10.22-7ca5933", "2024.11.05-abc1234"}} {
		running := reg.Push(t, itest.Busybox, "hs/"+app+":"+tags[0])
		reg.Push(t, itest.Busybox, "hs/"+app+":"+tags[1])
		key := map[string]string{"vaultwarden": "VAULTWARDEN_IMAGE", "it-tools": "ITTOOLS_IMAGE"}[app]
		if err := envfile.Upsert(repo.Path(app, ".env"), key, running); err != nil {
			t.Fatal(err)
		}
		itest.WriteFile(t, repo.Root, app+"/docker-compose.override.yml",
			"services:\n  "+app+":\n    command: [\"sleep\", \"3600\"]\n    "+itest.StopNow+"\n    healthcheck: {disable: true}\n")
	}
	dk := docker.New(repo.Root)
	if err := dk.EnsureNetwork("homeserver-edge"); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"vaultwarden", "it-tools"} {
		if out, err := dk.Combined(repo.Path(app), "compose", "up", "-d"); err != nil {
			t.Fatalf("up %s: %v\n%s", app, err, out)
		}
	}
	d := newDash(t, repo, &registry.Client{HTTP: reg.HTTP})
	d.login()
	steps := []struct {
		name     string
		do       func() (int, string)
		wantCode int
		want     []string
		notWant  string
	}{
		{"nothing to apply before a check", func() (int, string) {
			resp, body := d.post("/admin/updates/apply", url.Values{"name": {"vaultwarden"}})
			return resp.StatusCode, body
		}, 404, nil, ""},
		{"check", func() (int, string) { resp, body := d.post("/admin/updates/check", nil); return resp.StatusCode, body },
			200, []string{"vaultwarden", "NEWER RELEASE 2.0.0", "NEWER RELEASE 2024.11.05-abc1234", "[done]"}, ""},
		{"the page", func() (int, string) { resp, body := d.get("/admin/updates"); return resp.StatusCode, body },
			200, []string{"major upgrade", "Apply all routine updates (1)"}, "No check has run yet"},
		{"an app the check didn't find", func() (int, string) {
			resp, body := d.post("/admin/updates/apply", url.Values{"name": {"caddy; rm -rf /"}})
			return resp.StatusCode, body
		}, 404, nil, ""},
		{"GET", func() (int, string) { resp, body := d.get("/admin/updates/apply"); return resp.StatusCode, body }, 405, nil, ""},
		{"while another operation runs", func() (int, string) {
			l, err := d.lock.Acquire("test holder", 0)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Release()
			resp, body := d.post("/admin/updates/apply", url.Values{"name": {"all"}})
			return resp.StatusCode, body
		}, 409, []string{"test holder"}, ""},
		{"apply all", func() (int, string) {
			st := d.waitJob(d.startJob("/admin/updates/apply", url.Values{"name": {"all"}}))
			if !st.OK {
				return 500, st.Out
			}
			return 200, st.Out
		}, 200, []string{"skipping vaultwarden: 1.0.0 -> 2.0.0 is a major upgrade", "pinned ITTOOLS_IMAGE="}, ""},
		{"the result is applied", func() (int, string) {
			kv, _ := envfile.Read(repo.Path("it-tools/.env"))
			return 200, fmt.Sprintf("env %s runs %s vw %s", kv["ITTOOLS_IMAGE"], dk.ContainerImage("it-tools"), dk.ContainerImage("vaultwarden"))
		}, 200, []string{"env " + reg.Host + "/hs/it-tools:2024.11.05-abc1234 runs " + reg.Host + "/hs/it-tools:2024.11.05-abc1234",
			"vw " + reg.Host + "/hs/vaultwarden:1.0.0"}, ""},
		{"an apply clears the old results", func() (int, string) { resp, body := d.get("/admin/updates"); return resp.StatusCode, body },
			200, []string{"No check has run yet"}, ""},
	}
	for _, st := range steps {
		code, body := st.do()
		if code != st.wantCode {
			t.Fatalf("%s: %d\n%s", st.name, code, body)
		}
		for _, w := range st.want {
			if !strings.Contains(body, w) {
				t.Fatalf("%s: lacks %q\n%s", st.name, w, body)
			}
		}
		if st.notWant != "" && strings.Contains(body, st.notWant) {
			t.Fatalf("%s: shows %q", st.name, st.notWant)
		}
	}
}

// TestBackupPages: the Backups page's forms — destination, retention, password — save what's valid
// and say why not otherwise; the restore only starts once RESTORE is typed, as a job the progress
// page follows.
func TestBackupPages(t *testing.T) {
	itest.Hsctl(t)
	itest.NeedRestic(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()
	flash := func(path string, form url.Values) (int, string) {
		resp, body := d.post(path, form)
		if resp.StatusCode != 303 {
			return resp.StatusCode, body
		}
		resp, body = d.get(resp.Header.Get("Location"))
		return resp.StatusCode, body
	}
	steps := []struct {
		name  string
		do    func() (int, string)
		want  []string
		check func() string
	}{
		{"a retention that keeps nothing", func() (int, string) {
			return flash("/admin/backup/config", url.Values{"keep_daily": {""}, "keep_weekly": {""}, "keep_monthly": {""}, "keep_rest": {""}})
		}, []string{"Not saved —"}, nil},
		{"a new retention", func() (int, string) {
			return flash("/admin/backup/config", url.Values{"keep_daily": {"14"}, "keep_weekly": {"4"}, "keep_monthly": {"12"}, "keep_rest": {""}})
		}, []string{"Saved."}, func() string {
			if kv, _ := envfile.Read(repo.Path(paths.BackupConf)); kv["RETENTION"] != "--keep-daily 14 --keep-weekly 4 --keep-monthly 12" {
				return fmt.Sprintf("backup.conf: %v", kv)
			}
			return ""
		}},
		{"an external disk", func() (int, string) {
			return flash("/admin/backup/config", url.Values{"repo": {"/mnt/usb/restic"}})
		}, []string{"/mnt/usb"}, func() string {
			if kv, _ := envfile.Read(repo.Path(paths.BackupConf)); kv["REQUIRE_MOUNT"] != "/mnt/usb" {
				return fmt.Sprintf("the guard didn't follow: %v", kv)
			}
			return ""
		}},
		{"a notification address that isn't a URL", func() (int, string) {
			return flash("/admin/backup/config", url.Values{"notify": {"ntfy.sh/x"}})
		}, []string{"must be an http(s):// URL"}, nil},
		{"S3 storage, its keys not stored yet", func() (int, string) {
			return flash("/admin/backup/config", url.Values{"repo": {"s3:https://s3.example.org/bucket/homeserver"}})
		}, []string{"Saved.", "under S3 storage keys", `<span class="tag bad">not stored</span>`, "its keys aren't stored yet"}, func() string {
			if kv, _ := envfile.Read(repo.Path(paths.BackupConf)); kv["RESTIC_REPO"] != "s3:https://s3.example.org/bucket/homeserver" || kv["REQUIRE_MOUNT"] != "" {
				return fmt.Sprintf("backup.conf: %v", kv)
			}
			return ""
		}},
		{"a secret key with a space in it", func() (int, string) {
			return flash("/admin/backup/storage", url.Values{"key_id": {s3KeyID}, "secret": {"two words"}})
		}, []string{"Not saved —"}, func() string {
			if fsutil.Exists(repo.Path(paths.BackupEnv)) {
				return ".backup-env was written all the same"
			}
			return ""
		}},
		{"the storage's keys, with a region", func() (int, string) {
			// A line of the operator's own stays in the file.
			itest.WriteFile(t, repo.Root, paths.BackupEnv, "# mine\nB2_ACCOUNT_ID=kept\n")
			return flash("/admin/backup/storage", url.Values{"key_id": {" " + s3KeyID + " "}, "secret": {s3Secret}, "region": {"eu-central-1"}})
		}, []string{"Saved the S3 storage keys", `<span class="tag ok">stored</span> <code>` + s3KeyID + `</code>`, "region <code>eu-central-1</code>"}, func() string {
			kv, _ := envfile.Read(repo.Path(paths.BackupEnv))
			if kv["AWS_ACCESS_KEY_ID"] != s3KeyID || kv["AWS_SECRET_ACCESS_KEY"] != s3Secret || kv["AWS_DEFAULT_REGION"] != "eu-central-1" || kv["B2_ACCOUNT_ID"] != "kept" {
				return fmt.Sprintf(".backup-env: %v", kv)
			}
			if fi, err := os.Stat(repo.Path(paths.BackupEnv)); err != nil || fi.Mode().Perm() != 0600 {
				return fmt.Sprintf(".backup-env's mode: %v %v", fi, err)
			}
			if _, page := d.get("/admin/backup"); strings.Contains(page, s3Secret) {
				return "the page shows the secret key"
			}
			if strings.Contains(d.log.String(), s3Secret) {
				return "the log shows the secret key"
			}
			return ""
		}},
		{"the region taken out, the secret left as it is", func() (int, string) {
			return flash("/admin/backup/storage", url.Values{"key_id": {s3KeyID}, "secret": {""}, "region": {""}})
		}, []string{"Saved the S3 storage keys"}, func() string {
			kv, _ := envfile.Read(repo.Path(paths.BackupEnv))
			if _, has := kv["AWS_DEFAULT_REGION"]; has || kv["AWS_SECRET_ACCESS_KEY"] != s3Secret || kv["B2_ACCOUNT_ID"] != "kept" {
				return fmt.Sprintf(".backup-env: %v", kv)
			}
			return ""
		}},
		{"passwords that don't match", func() (int, string) {
			return flash("/admin/backup/password", url.Values{"password": {"a-long-password-1"}, "confirm": {"a-long-password-2"}})
		}, []string{"don&#39;t match"}, nil},
		{"back to a local destination, guard off", func() (int, string) {
			return flash("/admin/backup/config", url.Values{"repo": {repo.Path("backups", "restic")}, "require_mount": {""}})
		}, []string{"Saved."}, nil},
		{"too short", func() (int, string) {
			return flash("/admin/backup/password", url.Values{"password": {"short"}, "confirm": {"short"}})
		}, []string{"at least 12"}, nil},
		{"set before init", func() (int, string) {
			return flash("/admin/backup/password", url.Values{"password": {"a-long-password-1"}, "confirm": {"a-long-password-1"}})
		}, []string{"Saved the backup password"}, func() string {
			if strings.TrimSpace(itest.ReadFile(repo.Path(paths.ResticPassword))) != "a-long-password-1" {
				return "not saved"
			}
			return ""
		}},
		{"restore without typing RESTORE", func() (int, string) {
			return flash("/admin/backup/restore", url.Values{"confirm": {"yes"}})
		}, []string{"Type RESTORE to confirm"}, nil},
		{"restore with a snapshot ID that isn't one", func() (int, string) {
			return flash("/admin/backup/restore", url.Values{"confirm": {"RESTORE"}, "snapshot": {"--target=/etc"}})
		}, []string{"look like a snapshot ID"}, nil},
		{"restore", func() (int, string) {
			resp, body := d.post("/admin/backup/restore", url.Values{"confirm": {"RESTORE"}})
			loc := resp.Header.Get("Location")
			if resp.StatusCode != 303 || !strings.HasPrefix(loc, "/admin/backup/restore/progress?id=") {
				return resp.StatusCode, body
			}
			st := d.waitJob(strings.TrimPrefix(loc, "/admin/backup/restore/progress?id="))
			return 200, st.Out
		}, []string{"$ hsctl backup restore --into-volumes --yes", "repository does not exist", "[command exited with error"}, nil},
	}
	for _, st := range steps {
		code, body := st.do()
		if code != 200 {
			t.Fatalf("%s: %d\n%s", st.name, code, body)
		}
		for _, w := range st.want {
			if !strings.Contains(body, w) {
				t.Fatalf("%s: lacks %q\n%s", st.name, w, body)
			}
		}
		if st.check != nil {
			if msg := st.check(); msg != "" {
				t.Fatalf("%s: %s", st.name, msg)
			}
		}
	}
}

// TestRemote drives the Remote access page: tokens are checked and stored without ever reaching a
// job's arguments, the forms only start hsctl with values of a plain shape, and the old control
// plane is deleted only when its name is typed.
func TestRemote(t *testing.T) {
	itest.Hsctl(t)
	itest.NeedDocker(t)
	repo := configured(t)
	d := newDash(t, repo, nil)
	d.login()

	_, body := d.get("/admin/remote")
	for _, want := range []string{"<title>Remote access</title>", "not set up", "On a VPS", "On this server", "NetBird Cloud",
		"Cloudflare API token", "AWS Lightsail keys", "DigitalOcean keys", "https://10.0.0.5", "Frankfurt (eu-central-1)", "Frankfurt (fra1)",
		`name="key.DIGITALOCEAN_TOKEN"`, "Add a provider of your own", "comes with hsctl"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, notYet := range []string{"Move the control plane", "Delete the old control plane", "Undo the move"} {
		if strings.Contains(body, notYet) {
			t.Errorf("the page offers %q before anything is set up", notYet)
		}
	}

	t.Run("tokens", func(t *testing.T) {
		cf := "0123456789abcdefghijABCDEFGHIJ0123456789"
		secret := "wJalrXUtnFEMI/" + "K7MDENG/bPxRfiCYEXAMPLEKEY"
		for _, c := range []struct {
			name    string
			form    url.Values
			wantErr string
		}{
			{"empty", url.Values{"kind": {"cloudflare"}, "value": {" "}}, "the box was empty"},
			{"wrong shape", url.Values{"kind": {"cloudflare"}, "value": {"nope"}}, "Cloudflare"},
			{"unknown kind", url.Values{"kind": {"github"}, "value": {"x"}}, "unknown token"},
			{"half an AWS key", url.Values{"kind": {"provider"}, "provider": {"aws"}, "key.AWS_ACCESS_KEY_ID": {"AKIA" + "ABCDEFGHIJKLMNOP"}, "key.AWS_SECRET_ACCESS_KEY": {"short"}},
				"look like AWS Lightsail&#39;s secret access key"},
			{"a provider that isn't there", url.Values{"kind": {"provider"}, "provider": {"moon"}, "key.X": {"y"}}, "no VPS provider"},
			{"cloudflare", url.Values{"kind": {"cloudflare"}, "value": {cf}}, ""},
			{"aws", url.Values{"kind": {"provider"}, "provider": {"aws"}, "key.AWS_ACCESS_KEY_ID": {"AKIA" + "ABCDEFGHIJKLMNOP"}, "key.AWS_SECRET_ACCESS_KEY": {secret}}, ""},
		} {
			resp, _ := d.post("/admin/remote/token", c.form)
			if resp.StatusCode != 303 {
				t.Fatalf("%s: %d", c.name, resp.StatusCode)
			}
			_, page := d.get("/admin/remote")
			switch {
			case c.wantErr != "" && !strings.Contains(page, c.wantErr):
				t.Errorf("%s: the page doesn't say %q", c.name, c.wantErr)
			case c.wantErr == "" && !strings.Contains(page, "It isn&#39;t shown again"):
				t.Errorf("%s: not confirmed as saved", c.name)
			}
			if strings.Contains(page, cf) || strings.Contains(page, secret) {
				t.Fatalf("%s: the page shows a stored token", c.name)
			}
		}
		kv, err := envfile.Read(repo.Path("infra", ".env"))
		if err != nil || kv["CLOUDFLARE_API_TOKEN"] != cf || kv["AWS_SECRET_ACCESS_KEY"] != "" {
			t.Errorf("infra/.env = %v, %v", kv, err)
		}
		if kv, err := envfile.Read(repo.Path("infra", "state", "aws", "keys.env")); err != nil || kv["AWS_SECRET_ACCESS_KEY"] != secret {
			t.Errorf("the AWS keys = %v, %v", kv, err)
		}
		if _, page := d.get("/admin/remote"); !strings.Contains(page, `AWS Lightsail keys <span class="tag ok">stored</span>`) ||
			!strings.Contains(page, `DigitalOcean keys <span class="tag bad">missing</span>`) {
			t.Error("the page doesn't show which provider's keys are stored")
		}
		if resp, _ := d.get("/admin/remote/token"); resp.StatusCode != 303 {
			t.Errorf("GET = %d, want a redirect back to the page", resp.StatusCode)
		}
	})

	t.Run("a provider of your own", func(t *testing.T) {
		upload := func(name string, files map[string]string) string {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("name", name)
			for n, content := range files {
				// As a browser sends a picked folder's files: with the folder in front.
				fw, _ := mw.CreateFormFile("files", "myprovider/"+n)
				_, _ = fw.Write([]byte(content))
			}
			mw.Close()
			req, _ := http.NewRequest("POST", d.url+"/admin/remote/provider/add", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			resp, err := d.c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 303 {
				t.Fatalf("add %s = %d", name, resp.StatusCode)
			}
			_, page := d.get("/admin/remote")
			return page
		}
		manifest := `{"name": "Hetzner Cloud", "summary": "A small cloud server.", "cost": "About 5 EUR a month",
  "keys": [{"env": "HCLOUD_TOKEN", "label": "API token"}], "regions": [{"id": "fsn1", "name": "Falkenstein"}],
  "plans": [{"id": "cx22"}], "server": "hcloud_server"}`
		tf := `terraform {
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
		for _, c := range []struct {
			name, id string
			files    map[string]string
			want     string
		}{
			{"no Terraform", "hetzner", map[string]string{"provider.json": manifest}, "needs at least provider.json and main.tf"},
			{"code without the contract", "hetzner", map[string]string{"provider.json": manifest, "main.tf": "# empty"}, "declares no variable &#34;region&#34;"},
			{"a name that's taken", "aws", map[string]string{"provider.json": manifest, "main.tf": tf}, "comes with hsctl"},
			{"a bad name", "../x", map[string]string{"provider.json": manifest, "main.tf": tf}, "a provider&#39;s name is"},
		} {
			if page := upload(c.id, c.files); !strings.Contains(page, "Not added") || !strings.Contains(page, c.want) {
				t.Errorf("%s: the page doesn't say %q", c.name, c.want)
			}
		}
		page := upload("hetzner", map[string]string{"provider.json": manifest, "main.tf": tf, "launch.sh": "#!/bin/sh\n"})
		for _, want := range []string{"Added Hetzner Cloud", "<b>Hetzner Cloud</b> <code>hetzner</code>", `name="key.HCLOUD_TOKEN"`, "Falkenstein (fsn1)",
			`name="provider" value="hetzner"`, "About 5 EUR a month"} {
			if !strings.Contains(page, want) {
				t.Errorf("after adding, the page lacks %q", want)
			}
		}
		if fi, err := os.Stat(repo.Path("infra", "providers", "hetzner", "launch.sh")); err != nil || fi.Mode().Perm() != 0755 {
			t.Errorf("the provider's files weren't installed: %v", err)
		}
		// Its keys are stored like any provider's.
		d.post("/admin/remote/token", url.Values{"kind": {"provider"}, "provider": {"hetzner"}, "key.HCLOUD_TOKEN": {"hc-secret-token"}})
		if kv, _ := envfile.Read(repo.Path("infra", "state", "hetzner", "keys.env")); kv["HCLOUD_TOKEN"] != "hc-secret-token" {
			t.Errorf("the added provider's keys = %v", kv)
		}
		// The ones that come with hsctl can't be removed; your own can, keys included.
		d.post("/admin/remote/provider/remove", url.Values{"provider": {"aws"}})
		if _, page := d.get("/admin/remote"); !strings.Contains(page, "Not removed") || !fsutil.Exists(repo.Path("infra", "providers", "aws", "main.tf")) {
			t.Error("aws was removed, or the refusal isn't shown")
		}
		d.post("/admin/remote/provider/remove", url.Values{"provider": {"hetzner"}})
		_, page = d.get("/admin/remote")
		if !strings.Contains(page, "Removed the provider hetzner") || fsutil.Exists(repo.Path("infra", "providers", "hetzner")) ||
			fsutil.Exists(repo.Path("infra", "state", "hetzner", "keys.env")) {
			t.Error("the added provider wasn't removed with its keys")
		}
	})

	t.Run("forms that don't start anything", func(t *testing.T) {
		for _, c := range []struct {
			name, path string
			form       url.Values
			want       int
		}{
			{"no choice", "/admin/remote/setup", url.Values{"app_domain": {"home.example.com"}}, 400},
			{"unknown choice", "/admin/remote/setup", url.Values{"on": {"moon"}}, 400},
			{"a flag as a value", "/admin/remote/setup", url.Values{"on": {"cloud"}, "app_domain": {"--rebuild"}}, 400},
			{"two words as a value", "/admin/remote/setup", url.Values{"on": {"vps"}, "app_domain": {"home.example.com"}, "domain": {"a.example.com --confirm x"}}, 400},
			{"move nowhere", "/admin/remote/move", url.Values{"to": {"cloud"}}, 400},
			{"move with a bad region", "/admin/remote/move", url.Values{"to": {"vps"}, "region": {"eu central"}}, 400},
			{"nothing old to delete", "/admin/remote/remove-old", url.Values{"confirm": {"homeserver"}}, 409},
		} {
			if resp, body := d.post(c.path, c.form); resp.StatusCode != c.want {
				t.Errorf("%s: %d %s, want %d", c.name, resp.StatusCode, body, c.want)
			}
		}
		if busy := d.lock.Busy(); busy != "" {
			t.Errorf("a refused form started something: %s", busy)
		}
	})

	t.Run("setup runs hsctl with the form's choices", func(t *testing.T) {
		// NetBird Cloud without its token: hsctl gets as far as saying what's missing, which shows
		// the form's values arrived as the right flags — and that a field of another choice (the
		// region) wasn't passed along.
		st := d.waitJob(d.startJob("/admin/remote/setup", url.Values{"on": {"cloud"}, "app_domain": {"home.example.com"},
			"url": {"https://api.netbird.io"}, "region": {"eu-central-1"}, "domain": {"netbird.example.com"}}))
		if st.OK {
			t.Fatalf("setup without a NetBird token succeeded:\n%s", st.Out)
		}
		for _, want := range []string{"$ hsctl controlplane setup --on cloud --app-domain home.example.com --url https://api.netbird.io\n", "a NetBird access token"} {
			if !strings.Contains(st.Out, want) {
				t.Errorf("the job's output lacks %q:\n%s", want, st.Out)
			}
		}
		c := config.NewStore(repo, config.LocalHost{}).Load()
		if c.ControlPlane != "cloud" || c.AppDomain != "home.example.com" || c.VPN {
			t.Errorf("settings = %+v", c)
		}
		_, page := d.get("/admin/remote")
		for _, want := range []string{"runs at NetBird Cloud", "https://api.netbird.io", "not joined", "Rejoin this server to the VPN"} {
			if !strings.Contains(page, want) {
				t.Errorf("the page lacks %q", want)
			}
		}
		if strings.Contains(page, "Move the control plane") {
			t.Error("NetBird Cloud can't be moved, but the page offers it")
		}
	})

	t.Run("moving and deleting the old place", func(t *testing.T) {
		// As after a move from this server to a VPS.
		store := config.NewStore(repo, config.LocalHost{})
		c := store.Load()
		c.ControlPlane, c.NetBirdDomain, c.DNSZone, c.VPSRegion = "vps", "netbird.example.com", "example.com", "eu-west-1"
		if err := store.Save(c); err != nil {
			t.Fatal(err)
		}
		itest.WriteFile(t, repo.Root, "infra/state/access.json", `{"servers":{"aws":{"ip":"203.0.113.7"}},"previous":"homeserver","moved_at":"2026-12-01T10:00:00Z"}`)
		_, page := d.get("/admin/remote")
		for _, want := range []string{"runs on a VPS", "203.0.113.7", "Move to this server", "Undo the move", "Delete the old control plane",
			"Type <code>homeserver</code>", `value="eu-west-1" selected`, "https://netbird-admin.home.example.com",
			"as it was at the move (1 Dec 2026, ", `value="digitalocean" form="setup" data-name="DigitalOcean"`, "Undo the move — the VPS can't be reached", "To have it at another, use <b>Move the control plane</b>"} {
			if !strings.Contains(page, want) {
				t.Errorf("the page lacks %q", want)
			}
		}
		if m := setupRadio.FindAllStringSubmatch(page, -1); !slices.ContainsFunc(m, func(r []string) bool { return r[1] == "digitalocean" && r[3] != "" }) {
			t.Errorf("the other provider's card isn't switched off while the control plane runs on a VPS: %v", m)
		}
		if strings.Contains(page, "Move to a VPS") {
			t.Error("it's on a VPS already, but the page offers moving it to one")
		}
		for _, wrong := range []string{"", "vps", "homeserver-netbird", "HOMESERVER"} {
			if resp, _ := d.post("/admin/remote/remove-old", url.Values{"confirm": {wrong}}); resp.StatusCode != 403 {
				t.Errorf("remove-old confirmed with %q = %d, want 403", wrong, resp.StatusCode)
			}
		}
		// With the name, hsctl is run with exactly it. (Here there's no stopped bundle to delete,
		// so compose has nothing to do; the state is what shows it went through.)
		st := d.waitJob(d.startJob("/admin/remote/remove-old", url.Values{"confirm": {"homeserver"}}))
		if !strings.Contains(st.Out, "$ hsctl controlplane remove-old --confirm homeserver\n") {
			t.Errorf("the job:\n%s", st.Out)
		}
		// A move asks hsctl, which refuses here for want of tokens it can use: nothing is created.
		st = d.waitJob(d.startJob("/admin/remote/move", url.Values{"to": {"homeserver"}, "region": {"eu-west-1"}}))
		if st.OK || !strings.Contains(st.Out, "$ hsctl controlplane move --to homeserver\n") {
			t.Errorf("the move job (ok=%v):\n%s", st.OK, st.Out)
		}
	})

	t.Run("the Command Center lists the remote access commands", func(t *testing.T) {
		_, page := d.get("/admin/commands")
		for _, want := range []string{"<h3>Remote access</h3>", "Check the app names", "Undo the last move", "Stop serving the app names"} {
			if !strings.Contains(page, want) {
				t.Errorf("the Command Center lacks %q", want)
			}
		}
		st := d.waitJob(d.startJob("/admin/run", url.Values{"slug": {"controlplane-status"}}))
		if !st.OK || !strings.Contains(st.Out, "The NetBird control plane runs on a VPS.") {
			t.Errorf("controlplane status (ok=%v):\n%s", st.OK, st.Out)
		}
	})
}
