package relocate

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
)

// A move of several apps (hsctl apps move A B …, or --all) is Move for each, one after the other:
// each app is stopped, backed up, restored at the new place and started there on its own, so a
// move that fails costs the app it was moving that move, and nothing else. Before the first one
// is touched, every app is checked for what Move would refuse it by this box's records. What only
// shows on the way (a server that turns out unfit, a copy there nothing here records) stops the
// run at that app: the ones before it stay moved, the ones after it stay where they are. The same
// command again moves the rest, since an app that is there already is passed over.

// MoveMany moves apps to o.To in the order given, each as Move moves it, with o's choices (o.App
// is ignored). o.Confirm names the apps whose moves were confirmed (ConfirmNames): each name goes
// to that app's move alone, so that several apps that each ask can be moved together.
func (s *Service) MoveMany(apps []string, o MoveOptions) error {
	to := strings.TrimSpace(o.To)
	cfg, st := s.Store.Loaded(), s.LoadState()
	var todo []string
	for _, app := range apps {
		app = strings.TrimSpace(app)
		if slices.Contains(todo, app) {
			continue
		}
		if layout.IsApp(app) && to != "" && there(st, app, to) {
			s.say("%s runs on %s already.", app, placeWords(to))
			continue
		}
		if err := s.refusal(cfg, st, one(o, app)); err != nil {
			var ce *infra.ConfirmError
			if errors.As(err, &ce) {
				return err
			}
			return fmt.Errorf("%w\nNothing was moved: every app is checked before the first one moves", err)
		}
		todo = append(todo, app)
	}
	for i, app := range todo {
		if len(todo) > 1 {
			s.say("\n==== %s (%d of %d) to %s ====", app, i+1, len(todo), placeWords(to))
		}
		if err := s.Move(one(o, app)); err != nil {
			var more []string
			if i > 0 {
				more = append(more, fmt.Sprintf("Moved to %s before it: %s.", placeWords(to), strings.Join(todo[:i], ", ")))
			}
			if rest := todo[i+1:]; len(rest) > 0 {
				more = append(more, "Not started: "+strings.Join(rest, ", ")+".")
			}
			if len(more) == 0 {
				return err
			}
			more = append(more, "The same command again moves what is left: an app that is there already is passed over.")
			return fmt.Errorf("moving %s: %w\n%s", app, err, strings.Join(more, "\n"))
		}
	}
	if len(todo) > 1 {
		s.say("\nMoved to %s: %s.", placeWords(to), strings.Join(todo, ", "))
	}
	return nil
}

// Movable is what a move of every app to place takes (hsctl apps move --all): the apps that can
// go there as things are, in the stack's order, and the others, each with why it stays. Pi-hole,
// which never moves, and an app that is there already are in neither.
func (s *Service) Movable(to string, o MoveOptions) (apps, left []string) {
	to = strings.TrimSpace(to)
	o.To = to
	cfg, st := s.Store.Loaded(), s.LoadState()
	for _, app := range layout.Apps() {
		if layout.HomeOnly[app] != "" || there(st, app, to) {
			continue
		}
		err := s.refusal(cfg, st, one(o, app))
		var ce *infra.ConfirmError
		switch {
		case errors.As(err, &ce):
			left = append(left, fmt.Sprintf("%s: its move asks for its name first, so it is moved on its own: sudo hsctl apps move %s --to %s",
				app, app, to))
		case err != nil:
			left = append(left, app+": "+firstLine(err.Error()))
		default:
			apps = append(apps, app)
		}
	}
	return apps, left
}

// one is o for app's own move: the confirmation goes along only when it names app.
func one(o MoveOptions, app string) MoveOptions {
	o.App = app
	if slices.Contains(ConfirmNames(o.Confirm), app) {
		o.Confirm = app
	} else {
		o.Confirm = ""
	}
	return o
}

// ConfirmNames are the apps' names a confirmation for a move of several apps holds, separated by
// commas or spaces: --confirm vaultwarden,nextcloud.
func ConfirmNames(confirm string) []string {
	return strings.FieldsFunc(confirm, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// there reports whether app runs on to already, with nothing to give up first: Move would say
// it already runs there.
func there(st State, app, to string) bool {
	cur := st.Apps[app]
	return cur.place() == to && !(cur.Pending != nil && cur.Pending.Named && cur.Pending.To != to)
}
