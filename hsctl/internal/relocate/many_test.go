//go:build integration

package relocate_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// switchOff switches an app off, as hsctl apps disable records it.
func (w *world) switchOff(app string, off bool) {
	w.t.Helper()
	c := w.store.Loaded()
	c.SetDisabled(app, off)
	if err := w.store.Save(c); err != nil {
		w.t.Fatal(err)
	}
}

// TestMoveMany: several apps go to one place one after the other, each as one move takes it. An
// app the records already refuse stops them all before the first is touched, an app named twice
// moves once, and the same command again passes over what is there already.
func TestMoveMany(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	to := relocate.MoveOptions{To: "nas"}

	w.switchOff("stirling", true)
	err := s.MoveMany([]string{"vaultwarden", "stirling"}, to)
	if err == nil || !strings.Contains(err.Error(), "stirling is switched off") || !strings.Contains(err.Error(), "Nothing was moved") {
		t.Fatalf("with one app switched off: %v", err)
	}
	if len(w.state().Apps) != 0 || !running(w.home, "vaultwarden") {
		t.Fatalf("an app was touched before every app was checked: %+v\n%s", w.state().Apps, w.out.String())
	}
	w.switchOff("stirling", false)

	if err := s.MoveMany([]string{"vaultwarden", "stirling", "vaultwarden"}, to); err != nil {
		t.Fatalf("%v\n%s", err, w.out.String())
	}
	uses := s.Uses("nas")
	if !slices.Equal(uses, []string{"vaultwarden runs there", "stirling runs there"}) {
		t.Errorf("nas holds %q", uses)
	}
	for _, c := range []string{"vaultwarden", "stirling-pdf"} {
		if running(w.home, c) || !running(w.machines[serverHost].state, c) {
			t.Errorf("%s isn't running on nas alone", c)
		}
	}
	out := w.out.String()
	for _, want := range []string{"vaultwarden (1 of 2) to nas", "stirling (2 of 2) to nas", "Moved to nas: vaultwarden, stirling."} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}

	w.out.Reset()
	w.clearLog()
	backups := w.restic.backups
	if err := s.MoveMany([]string{"vaultwarden", "stirling"}, to); err != nil {
		t.Fatalf("the same move again: %v", err)
	}
	if out := w.out.String(); !strings.Contains(out, "vaultwarden runs on nas already.") || !strings.Contains(out, "stirling runs on nas already.") {
		t.Errorf("the same move again says:\n%s", out)
	}
	if w.index("ssh ") >= 0 || w.restic.backups != backups {
		t.Errorf("the same move again did something:\n%s", strings.Join(w.log(), "\n"))
	}
}

// TestMoveManyStopsAtTheFirstFailure: a move that fails puts its own app back and stops there;
// the apps before it stay moved, the ones after it aren't started, and the same command again
// moves what is left.
func TestMoveManyStopsAtTheFirstFailure(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	to := relocate.MoveOptions{To: "nas"}
	w.failOn(serverHost + "/stirling: compose up")
	err := s.MoveMany([]string{"vaultwarden", "stirling", "it-tools"}, to)
	if err == nil {
		t.Fatal("the run went through")
	}
	for _, want := range []string{"moving stirling", "Moved to nas before it: vaultwarden.", "Not started: it-tools.", "The same command again moves what is left"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	if uses := s.Uses("nas"); !slices.Equal(uses, []string{"vaultwarden runs there"}) {
		t.Errorf("nas holds %q", uses)
	}
	for _, c := range []string{"stirling-pdf", "it-tools"} {
		if !running(w.home, c) {
			t.Errorf("%s isn't running at home", c)
		}
	}

	itest.WriteFile(t, w.dir, "fail", "")
	if err := s.MoveMany([]string{"vaultwarden", "stirling", "it-tools"}, to); err != nil {
		t.Fatalf("the same command again: %v\n%s", err, w.out.String())
	}
	if uses := s.Uses("nas"); !slices.Equal(uses, []string{"vaultwarden runs there", "stirling runs there", "it-tools runs there"}) {
		t.Errorf("nas holds %q", uses)
	}
}

// TestMovable: --all takes every app that can go to the place, in the stack's order, and says
// why each other one stays. Pi-hole and an app that is there already are in neither list.
func TestMovable(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	if err := s.AddServer("box2", "ops@"+otherHost, 22); err != nil {
		t.Fatal(err)
	}
	w.mustMove(move("it-tools", "nas"))
	w.mustMove(move("it-tools", relocate.Home)) // its old copy stays on nas
	w.mustMove(move("imagetools", "box2"))
	w.switchOff("nextcloud", true)

	apps, left := s.Movable("box2", relocate.MoveOptions{})
	if !slices.Equal(apps, []string{"vaultwarden", "stirling"}) {
		t.Errorf("--all to box2 moves %q", apps)
	}
	if len(left) != 2 || !strings.HasPrefix(left[0], "nextcloud: nextcloud is switched off") ||
		!strings.HasPrefix(left[1], "it-tools: the old copy of it-tools") {
		t.Errorf("--all to box2 leaves out %q", left)
	}
	for _, l := range append(slices.Clone(apps), left...) {
		if strings.HasPrefix(l, "pihole") || strings.HasPrefix(l, "imagetools") {
			t.Errorf("%q is listed", l)
		}
	}

	// Back where its old copy is, it-tools can go; everything else can come home but nextcloud.
	if apps, _ := s.Movable("nas", relocate.MoveOptions{}); !slices.Equal(apps, []string{"vaultwarden", "stirling", "it-tools"}) {
		t.Errorf("--all to nas moves %q", apps)
	}
	if apps, left := s.Movable(relocate.Home, relocate.MoveOptions{}); !slices.Equal(apps, []string{"imagetools"}) || len(left) != 0 {
		t.Errorf("--all home moves %q, leaves out %q", apps, left)
	}
}

// TestMoveManyTakesANameForEach: when more than one of the apps asks for its name, each name
// goes to its own app's move, and the apps move together once every one is given.
func TestMoveManyTakesANameForEach(t *testing.T) {
	w := newWorld(t)
	w.killed(t, "publish vaultwarden nas", move("vaultwarden", "nas"))
	w.killed(t, "publish stirling nas", move("stirling", "nas"))
	home := relocate.MoveOptions{To: relocate.Home}
	both := []string{"vaultwarden", "stirling"}

	asksFirst(t, w.svc.MoveMany(both, home), "vaultwarden", "Give up the move")
	home.Confirm = "vaultwarden"
	asksFirst(t, w.svc.MoveMany(both, home), "stirling", "Give up the move")
	home.Confirm = "stirling"
	asksFirst(t, w.svc.MoveMany(both, home), "vaultwarden", "Give up the move")
	if len(w.state().Apps) != 2 {
		t.Fatalf("a move was given up before both were confirmed: %+v", w.state().Apps)
	}

	home.Confirm = "stirling, vaultwarden"
	if err := w.svc.MoveMany(both, home); err != nil {
		t.Fatalf("%v\n%s", err, w.out.String())
	}
	if len(w.state().Apps) != 0 {
		t.Errorf("still recorded: %+v", w.state().Apps)
	}
	for _, c := range []string{"vaultwarden", "stirling-pdf"} {
		if !running(w.home, c) {
			t.Errorf("%s doesn't run at home", c)
		}
	}
}
