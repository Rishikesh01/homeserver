//go:build integration

package interrupt

// itest's init refuses to run integration tests outside the sandbox (make test-integration).
import _ "github.com/Rishikesh01/homeserver/hsctl/internal/itest"
