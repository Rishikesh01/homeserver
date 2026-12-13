package controlplane

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A stream without the database's folder is refused when it is unpacked, and never takes the
// place of the data that is there.
func TestImportRefusesAStreamWithoutTheDatabase(t *testing.T) {
	data := t.TempDir()
	for _, d := range []string{"netbird", "proxy"} {
		if err := os.MkdirAll(filepath.Join(data, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	live := filepath.Join(data, "netbird", "store.db")
	if err := os.WriteFile(live, []byte("the devices"), 0600); err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	tw := tar.NewWriter(&stream)
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "proxy/", Mode: 0700})
	_ = tw.Close()
	run := func(script string, stdin *bytes.Buffer) error {
		c := exec.Command("sh", "-c", strings.ReplaceAll(script, "/data/", data+"/"))
		if stdin != nil {
			c.Stdin = stdin
		}
		return c.Run()
	}
	staged := run(stageScript, &stream)
	if staged == nil {
		t.Error("the stream was accepted")
	}
	committed := run(commitScript, nil)
	if b, _ := os.ReadFile(live); string(b) != "the devices" {
		t.Errorf("the live database is %q after stage (%v) and commit (%v)", b, staged, committed)
	}
}
