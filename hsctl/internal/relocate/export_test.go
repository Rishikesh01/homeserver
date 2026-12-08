package relocate

import (
	"io"
	"os"

	"github.com/Rishikesh01/homeserver/hsctl/internal/backup"
)

// ServerPlace is a server as the place a snapshot is put back, for testing it against a real Docker.
func ServerPlace(m Machine, image string, out io.Writer) backup.Place {
	return &serverPlace{m: m, image: image, out: out, err: out}
}

// Untar is the unpacking of a volume that came from a server.
var Untar = untar

// OnInterrupt has a test take the place of the process's signal handling: f is given the handler
// a move registers.
func (s *Service) OnInterrupt(f func(handler func(os.Signal)) func()) { s.onInterrupt = f }
