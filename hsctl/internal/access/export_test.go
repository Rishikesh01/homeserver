package access

import "os"

// OnInterrupt has a test take the place of the process's signal handling: f is given the handler
// an operation registers, and returns what takes it back.
func (s *Service) OnInterrupt(f func(handler func(os.Signal)) func()) { s.onInterrupt = f }
