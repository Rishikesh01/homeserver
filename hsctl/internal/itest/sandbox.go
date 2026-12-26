//go:build integration

package itest

import (
	"fmt"
	"os"
)

// SandboxMarker is a file only the test sandbox image (test/Dockerfile) has. The integration tests
// start, stop and delete real containers, networks and volumes, and their compose projects are
// named like the real stack's (caddy, vaultwarden, nextcloud, ...): run on the server itself, their
// cleanup takes the live stack down and deletes its data. So they run only in the sandbox.
const SandboxMarker = "/etc/hsctl-itest-sandbox"

// Every package with integration tests imports itest (TestEveryIntegrationPackageIsGuarded makes
// sure), so this runs before any of them, in every integration test binary.
func init() {
	if _, err := os.Stat(SandboxMarker); err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, `REFUSED: hsctl's integration tests run only inside the test sandbox.
They create and delete real Docker containers and volumes with the same names as the live stack,
so on this machine they would take it down and delete its data.
Run them with:  make -C hsctl test-integration   (PKG=./internal/web TESTRUN=TestName to narrow)
(%s is missing: this is not the sandbox.)
`, SandboxMarker)
	os.Exit(2)
}
