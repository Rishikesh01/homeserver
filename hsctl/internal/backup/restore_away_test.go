//go:build integration

package backup

import (
	"bytes"
	"strings"
	"testing"
)

// TestSayAway: a put-back names every app it leaves alone — the ones on another server — with
// the command that rolls each back to the same snapshot, named by its id: "latest" is another
// snapshot after the next backup.
func TestSayAway(t *testing.T) {
	var out bytes.Buffer
	s := &Service{Out: &out, Away: func() map[string]string { return nil }}
	s.sayAway("a1b2c3d4", false)
	if out.Len() != 0 {
		t.Errorf("with every app here there is nothing to say:\n%s", out.String())
	}
	s.Away = func() map[string]string { return map[string]string{"vaultwarden": "nas", "nextcloud": "vps"} }
	s.sayAway("a1b2c3d4", false)
	for _, want := range []string{"!! nextcloud runs on vps and is NOT rolled back by this", "kept in step with nas", "is left as it is too",
		"sudo hsctl apps move vaultwarden --to homeserver --snapshot a1b2c3d4\n", "sudo hsctl apps move nextcloud --to homeserver --snapshot a1b2c3d4\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Index(out.String(), "nextcloud") > strings.Index(out.String(), "vaultwarden") {
		t.Error("the apps aren't in a fixed order")
	}
	out.Reset()
	s.sayAway("", true)
	if !strings.Contains(out.String(), "was NOT rolled back") || !strings.Contains(out.String(), "--to homeserver --snapshot <id>") ||
		strings.Contains(out.String(), "--latest") {
		t.Errorf("output:\n%s", out.String())
	}
}
