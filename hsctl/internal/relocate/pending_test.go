//go:build integration

package relocate_test

import (
	"os"
	"path/filepath"
	"strings"
)

// What a move that never got recorded, or a copy nobody has on record, must not cost: the data
// that was written to the app meanwhile.

// holders lists every file in the world (this box's Docker and repo, the servers, every snapshot)
// that contains text.
func (w *world) holders(text string) []string {
	var found []string
	for _, root := range []string{w.dir, w.repo.Root} {
		_ = filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
			if err != nil || !fi.Mode().IsRegular() || filepath.Base(path) == "log" {
				return nil
			}
			if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), text) {
				found = append(found, path)
			}
			return nil
		})
	}
	return found
}

// cutOff is the tests' publisher that ends the process (a panic, recovered by killed) once the
// app's name was pointed at a place: the power going, or a kill, at the worst moment of a move.
type cutOff struct {
	publisher
	at string // "publish <app> <place>"
}

func (p cutOff) Publish(app, place string) error {
	err := p.publisher.Publish(app, place)
	if "publish "+app+" "+place == p.at {
		panic("the process is gone")
	}
	return err
}
