package access

import "os"

// OnInterrupt has a test take the place of the process's signal handling: f is given the handler
// an operation registers, and returns what takes it back.
func (s *Service) OnInterrupt(f func(handler func(os.Signal)) func()) { s.onInterrupt = f }

// CutOffAt has a move end at the point named as a kill would: nothing after it runs.
func (s *Service) CutOffAt(point string) {
	s.cutOff = func(p string) bool { return p == point }
}

// NoCutOff lets moves run to the end again.
func (s *Service) NoCutOff() { s.cutOff = nil }
