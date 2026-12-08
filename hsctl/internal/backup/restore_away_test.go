//go:build integration

package backup

import (
	"bytes"
	"strings"
	"testing"
)

// TestSayAway: a put-back names every app it doesn't reach — the ones on another server — with
// the command that rolls each back to the same snapshot.
func TestSayAway(t *testing.T) {
	var out bytes.Buffer
	s := &Service{Out: &out, Away: func() map[string]string { return nil }}
	s.sayAway("latest", false)
	if out.Len() != 0 {
		t.Errorf("with every app here there is nothing to say:\n%s", out.String())
	}
	s.Away = func() map[string]string { return map[string]string{"vaultwarden": "nas", "nextcloud": "vps"} }
	s.sayAway("latest", false)
	for _, want := range []string{"!! nextcloud runs on vps and is NOT rolled back by this", "the app's data from nas",
		"sudo hsctl apps move vaultwarden --to homeserver --latest\n", "sudo hsctl apps move nextcloud --to homeserver --latest\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Index(out.String(), "nextcloud") > strings.Index(out.String(), "vaultwarden") {
		t.Error("the apps aren't in a fixed order")
	}
	out.Reset()
	s.sayAway("a1b2c3d4", true)
	if !strings.Contains(out.String(), "was NOT rolled back") || !strings.Contains(out.String(), "--to homeserver --snapshot a1b2c3d4\n") {
		t.Errorf("output:\n%s", out.String())
	}
}
