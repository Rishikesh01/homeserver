//go:build integration

package provider_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/provider"
)

// TestSignAWS: the signature is AWS's, checked against the example in its documentation.
func TestSignAWS(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	provider.SignAWS(req, nil, "AKIDEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "iam", "us-east-1",
		time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, " +
		"SignedHeaders=content-type;host;x-amz-date, Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization =\n %s\nwant\n %s", got, want)
	}
}

// TestFetch: a listing asks the provider's API with the provider's key and reads the list out of
// the answer as the manifest describes it.
func TestFetch(t *testing.T) {
	var got *http.Request
	var body string
	answer, status := "", 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, body = r, string(b)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	keys := map[string]string{"DO_TOKEN": "secret", "AWS_ACCESS_KEY_ID": "AKIDEXAMPLE", "AWS_SECRET_ACCESS_KEY": "shh"}
	ids := func(opts []provider.Option) string {
		var out []string
		for _, o := range opts {
			out = append(out, o.ID+"="+o.Name)
		}
		return strings.Join(out, "; ")
	}

	sizes := `{"sizes":[
	  {"slug":"s-2vcpu-4gb","memory":4096,"vcpus":2,"price_monthly":24.0,"available":true,"regions":["fra1","nyc1"]},
	  {"slug":"s-1vcpu-2gb","memory":2048,"vcpus":1,"price_monthly":12.5,"available":true,"regions":["fra1"]},
	  {"slug":"old-512mb","memory":512,"vcpus":1,"price_monthly":4,"available":false,"regions":["fra1"]},
	  {"slug":"not a word","available":true,"regions":["fra1"]},
	  "nonsense"]}`
	cases := []struct {
		name    string
		l       provider.Listing
		answer  string
		status  int
		want    string
		wantErr string
		check   func(t *testing.T)
	}{
		{name: "bearer, filtered, named from a template, sorted",
			l: provider.Listing{URL: srv.URL + "/v2/sizes?per_page=200", Auth: provider.Auth{Type: "bearer", Token: "DO_TOKEN"},
				Items: "sizes", ID: "slug", Name: "{vcpus} vCPU, {memory} MB — ${price_monthly} a month",
				Where: map[string]any{"available": true, "regions": "fra1"}},
			answer: sizes, want: "s-1vcpu-2gb=1 vCPU, 2048 MB — $12.5 a month; s-2vcpu-4gb=2 vCPU, 4096 MB — $24 a month",
			check: func(t *testing.T) {
				if got.Method != "GET" || got.Header.Get("Authorization") != "Bearer secret" || got.URL.RawQuery != "per_page=200" {
					t.Errorf("request: %s %s, Authorization %q", got.Method, got.URL, got.Header.Get("Authorization"))
				}
			}},
		{name: "a list field that lacks the value drops the item",
			l: provider.Listing{URL: srv.URL, Auth: provider.Auth{Type: "bearer", Token: "DO_TOKEN"}, Items: "sizes", ID: "slug",
				Where: map[string]any{"regions": "nyc1"}},
			answer: sizes, want: "s-2vcpu-4gb="},
		{name: "aws: a signed POST with the manifest's headers",
			l: provider.Listing{URL: srv.URL + "/", Body: "{}", Headers: map[string]string{"X-Amz-Target": "Lightsail_20161128.GetRegions",
				"Content-Type": "application/x-amz-json-1.1"}, Auth: provider.Auth{Type: "aws", Service: "lightsail", Region: "us-east-1"},
				Items: "regions", ID: "name", Name: "{displayName}"},
			answer: `{"regions":[{"name":"eu-central-1","displayName":"Frankfurt"}]}`, want: "eu-central-1=Frankfurt",
			check: func(t *testing.T) {
				auth := got.Header.Get("Authorization")
				if got.Method != "POST" || body != "{}" || got.Header.Get("X-Amz-Target") != "Lightsail_20161128.GetRegions" ||
					!strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") || !strings.Contains(auth, "/us-east-1/lightsail/aws4_request") ||
					!strings.Contains(auth, "x-amz-target") || strings.Contains(auth, "shh") || got.Header.Get("X-Amz-Date") == "" {
					t.Errorf("request: %s %q, headers %v", got.Method, body, got.Header)
				}
			}},
		{name: "refused keys", l: provider.Listing{URL: srv.URL, Auth: provider.Auth{Type: "bearer", Token: "DO_TOKEN"}, Items: "sizes", ID: "slug"},
			answer: `{"id":"Unauthorized","message":"Unable to authenticate you"}`, status: 401, wantErr: "401 Unauthorized"},
		{name: "not JSON", l: provider.Listing{URL: srv.URL, Auth: provider.Auth{Type: "bearer", Token: "DO_TOKEN"}, Items: "sizes", ID: "slug"},
			answer: "<html>maintenance</html>", wantErr: "didn't answer with JSON"},
		{name: "no such list", l: provider.Listing{URL: srv.URL, Auth: provider.Auth{Type: "bearer", Token: "DO_TOKEN"}, Items: "plans", ID: "slug"},
			answer: sizes, wantErr: `no list "plans"`},
		{name: "nothing left after the filter", l: provider.Listing{URL: srv.URL, Auth: provider.Auth{Type: "bearer", Token: "DO_TOKEN"}, Items: "sizes",
			ID: "slug", Where: map[string]any{"regions": "moon1"}}, answer: sizes, wantErr: "lists nothing usable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			answer, status = c.answer, 200
			if c.status != 0 {
				status = c.status
			}
			opts, err := c.l.Fetch(context.Background(), keys)
			switch {
			case c.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Fetch = %v, %v; want an error with %q", opts, err, c.wantErr)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Errorf("the error carries the key: %v", err)
				}
			case err != nil:
				t.Fatal(err)
			case ids(opts) != c.want:
				t.Errorf("Fetch = %q, want %q", ids(opts), c.want)
			}
			if c.check != nil {
				c.check(t)
			}
		})
	}

	// A redirect is not followed: the key goes to the address the manifest names and nowhere else.
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer redirect.Close()
	l := provider.Listing{URL: redirect.URL, Auth: provider.Auth{Type: "bearer", Token: "DO_TOKEN"}, Items: "sizes", ID: "slug"}
	if _, err := l.Fetch(context.Background(), keys); err == nil || elsewhere != 0 {
		t.Errorf("a redirect was followed %d times (err %v)", elsewhere, err)
	}
}

// TestLiveManifest: what a manifest's "live" part may say, and that the shipped providers' own
// parts pass.
func TestLiveManifest(t *testing.T) {
	tf := `terraform {
  backend "local" {}
}
variable "region" {}
variable "plan" {}
variable "name" {}
variable "ssh_public_key" {}
variable "ssh_from" {}
resource "x_server" "s" {}
output "ipv4" { value = "" }
output "ssh_user" { value = "" }
output "name" { value = "" }
`
	manifest := func(live string) []byte {
		return []byte(`{"name":"X","keys":[{"env":"X_TOKEN","label":"Token"}],"server":"x_server","live":` + live + `}`)
	}
	for _, c := range []struct{ name, live, want string }{
		{"complete", `{"regions":{"url":"https://api.x.test/regions","auth":{"type":"bearer","token":"X_TOKEN"},"items":"regions","id":"slug"}}`, ""},
		{"plain http", `{"regions":{"url":"http://api.x.test/regions","auth":{"type":"bearer","token":"X_TOKEN"},"items":"regions","id":"slug"}}`, "isn't an https:// address"},
		{"another provider's key", `{"plans":{"url":"https://api.x.test/p","auth":{"type":"bearer","token":"CF_API_TOKEN"},"items":"p","id":"id"}}`, `"CF_API_TOKEN" isn't one of this provider's keys`},
		{"aws without aws keys", `{"regions":{"url":"https://api.x.test/","auth":{"type":"aws","service":"s","region":"r"},"items":"regions","id":"name"}}`, "AWS_ACCESS_KEY_ID"},
		{"unknown auth", `{"regions":{"url":"https://api.x.test/","auth":{"type":"basic"},"items":"regions","id":"name"}}`, `"basic" isn't "bearer" or "aws"`},
		{"no id", `{"regions":{"url":"https://api.x.test/","auth":{"type":"bearer","token":"X_TOKEN"},"items":"regions"}}`, "both are needed"},
	} {
		_, err := provider.Parse("x", manifest(c.live), []byte(tf))
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: Parse = %v, want %q", c.name, err, c.want)
		}
	}
	dir := provider.Dir(itest.SourceRoot(t))
	for _, id := range []string{"aws", "digitalocean"} {
		p, err := provider.Load(dir, id)
		if err != nil || p.Live.Regions == nil || p.Live.Plans == nil {
			t.Errorf("%s: %v (live regions %v, plans %v)", id, err, p.Live.Regions != nil, p.Live.Plans != nil)
		}
		if !p.AppServers {
			t.Errorf("%s doesn't make servers for apps", id)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, id, provider.Manifest)); !strings.Contains(string(b), p.DefaultPlan) {
			t.Errorf("%s: default plan %q isn't in its manifest", id, p.DefaultPlan)
		}
	}
}
