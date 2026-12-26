//go:build integration

package remote_test

// itest's init refuses to run integration tests outside the sandbox (make test-integration).
import _ "github.com/Rishikesh01/homeserver/hsctl/internal/itest"
