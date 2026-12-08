//go:build integration

package relocate_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/interrupt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/itest"
	"github.com/Rishikesh01/homeserver/hsctl/internal/layout"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
)

// TestOldCopyWithUnsavedData: an app brought home as a snapshot has it leaves a copy on its server
// that holds what was written there since — in no backup. Moving the app back would replace that
// copy, and remove-old deletes it: both say so and ask for the app's name first.
func TestOldCopyWithUnsavedData(t *testing.T) {
	w := newWorld(t)
	s := w.svc
	nas := w.machines[serverHost]
	onNas := func() string { return itest.ReadFile(volume(nas.state, layout.VaultwardenVolume, "db.sqlite3")) }
	w.mustMove(move("vaultwarden", "nas"))
	if w.state().Apps["vaultwarden"].Unsaved {
		t.Fatal("the copy a move from here leaves is in the backup it took: nothing in it is unsaved")
	}
	// Written on the server after the snapshot the move took.
	itest.WriteFile(t, volume(nas.state, layout.VaultwardenVolume), "db.sqlite3", "vault db v2")
	w.out.Reset()
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Latest: true})
	if a := w.state().Apps["vaultwarden"]; !a.Unsaved || a.Previous != "nas" {
		t.Fatalf("after coming home as a snapshot has it: %+v", a)
	}
	if !strings.Contains(w.out.String(), "nothing else does") || !strings.Contains(w.out.String(), "Both ask first") {
		t.Errorf("the move didn't say the copy on the server holds what no backup has:\n%s", w.out.String())
	}
	if onNas() != "vault db v2" {
		t.Fatal("the copy on the server lost what was written to it")
	}

	// Back to the server: refused until the app's name is typed, with nothing stopped or changed.
	w.clearLog()
	var ce *infra.ConfirmError
	err := s.Move(move("vaultwarden", "nas"))
	if !errors.As(err, &ce) || ce.Want != "vaultwarden" || len(ce.Losses) != 1 || !strings.Contains(ce.Losses[0], "no backup has it") {
		t.Fatalf("Move back over a copy with unsaved data = %v, want it to ask for the app's name", err)
	}
	if onNas() != "vault db v2" || !running(w.home, "vaultwarden") || w.index("home/vaultwarden: compose down") >= 0 || w.index("restic") >= 0 {
		t.Errorf("the refused move did something:\n%s", strings.Join(w.log(), "\n"))
	}
	if err := s.Move(relocate.MoveOptions{App: "vaultwarden", To: "nas", Confirm: "nas"}); !errors.As(err, &ce) {
		t.Errorf("Move with another word than the app's name = %v", err)
	}
	// Deleting it asks the same.
	if err := s.RemoveOld("vaultwarden", "", false); !errors.As(err, &ce) || !slices.ContainsFunc(ce.Losses, func(l string) bool {
		return strings.Contains(l, "No backup has it")
	}) {
		t.Errorf("RemoveOld of a copy with unsaved data = %v, want the loss named", err)
	}
	if want, losses := s.OldCopy("vaultwarden"); want != "vaultwarden" || !slices.ContainsFunc(losses, func(l string) bool {
		return strings.Contains(l, "No backup has it")
	}) {
		t.Errorf("OldCopy = %q, %v", want, losses)
	}

	// Typed, the move goes through; the copy it leaves at home is in the backup it took.
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "nas", Confirm: "vaultwarden"})
	if a := w.state().Apps["vaultwarden"]; a.Unsaved || a.On != "nas" || onNas() != "vault db v1" {
		t.Errorf("after the confirmed move: %+v, data on the server %q", a, onNas())
	}
}

// TestComingHomeFreshLeavesNothingUnsaved: the default way home fetches the app as it is on its
// server and takes a backup of it; moving it back needs no confirmation.
func TestComingHomeFreshLeavesNothingUnsaved(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	w.mustMove(move("vaultwarden", "homeserver"))
	if a := w.state().Apps["vaultwarden"]; a.Unsaved {
		t.Fatalf("recorded %+v", a)
	}
	w.mustMove(move("vaultwarden", "nas"))
	// Deleting the copy drops the mark with it.
	w.mustMove(relocate.MoveOptions{App: "vaultwarden", To: "homeserver", Latest: true})
	if err := w.svc.RemoveOld("vaultwarden", "vaultwarden", false); err != nil {
		t.Fatal(err)
	}
	if a, ok := w.state().Apps["vaultwarden"]; ok {
		t.Errorf("after the old copy was deleted the app is still recorded: %+v", a)
	}
}

// interruptOn has the test take the place of the process's signals: it returns what tells the
// move to stop (and waits for the handler to have said text), and what is closed once the
// handler has returned — when the process would exit.
func interruptOn(t *testing.T, w *world, text string) (fire func(), exited chan struct{}) {
	t.Helper()
	grace := interrupt.Grace
	interrupt.Grace = time.Millisecond
	t.Cleanup(func() { interrupt.Grace = grace })
	var handler func(os.Signal)
	w.svc.OnInterrupt(func(h func(os.Signal)) func() {
		handler = h
		return func() {}
	})
	exited = make(chan struct{})
	fired := false
	return func() {
		if fired {
			return
		}
		fired = true
		go func() {
			handler(os.Interrupt)
			close(exited)
		}()
		if text == "" {
			<-exited
			return
		}
		deadline := time.Now().Add(10 * time.Second)
		for !strings.Contains(w.out.String(), text) {
			if time.Now().After(deadline) {
				t.Errorf("the handler never said %q", text)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}, exited
}

// TestMoveInterruptedWhileTheAppIsMade: told to stop while the app is being made on the server,
// the move finishes the step, removes what it made there and starts the app where it was. The
// process doesn't exit before that.
func TestMoveInterruptedWhileTheAppIsMade(t *testing.T) {
	for _, at := range []string{"compose up", "compose down", "run"} {
		t.Run(at, func(t *testing.T) {
			w := newWorld(t)
			nas := w.machines[serverHost]
			fire, exited := interruptOn(t, w, "then the move is undone")
			seenBackup := false
			w.onBackup = func() { seenBackup = true }
			w.onDocker = func(host, dir string, args []string) {
				if seenBackup && host == serverHost && strings.HasPrefix(strings.Join(args, " "), at) {
					fire()
				}
			}
			err := w.svc.Move(move("vaultwarden", "nas"))
			if !errors.Is(err, interrupt.ErrStopped) || !strings.Contains(err.Error(), "vaultwarden is running on this server again") ||
				!strings.Contains(err.Error(), "has been removed") {
				t.Fatalf("Move interrupted at %q = %v\n%s", at, err, strings.Join(w.log(), "\n"))
			}
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				t.Fatal("the handler never returned after the move had")
			}
			if left := nas.has("vaultwarden"); len(left) > 0 {
				t.Errorf("left on the server: %v", left)
			}
			if !running(w.home, "vaultwarden") || len(w.state().Apps) != 0 {
				t.Errorf("the app doesn't run at home as before: recorded %+v", w.state().Apps)
			}
			if _, err := os.Stat(w.repo.Path("backups", "move")); err == nil {
				t.Error("the extracted copy of the app's data was left behind")
			}
		})
	}
}

// TestMoveInterruptedBeforeTheServerIsTouched: told to stop during the backup, the app is started
// again where it runs and nothing is made on the server.
func TestMoveInterruptedBeforeTheServerIsTouched(t *testing.T) {
	w := newWorld(t)
	nas := w.machines[serverHost]
	fire, exited := interruptOn(t, w, "")
	w.onBackup = fire
	err := w.svc.Move(move("vaultwarden", "nas"))
	if !errors.Is(err, interrupt.ErrStopped) {
		t.Fatalf("Move interrupted during its backup = %v", err)
	}
	<-exited
	if !strings.Contains(w.out.String(), "vaultwarden is running on this server again. Nothing was changed on nas") {
		t.Errorf("output:\n%s", w.out.String())
	}
	if left := nas.has("vaultwarden"); len(left) > 0 || !running(w.home, "vaultwarden") || len(w.state().Apps) != 0 {
		t.Errorf("left on the server: %v; recorded %+v", left, w.state().Apps)
	}
	if _, err := os.Stat(filepath.Join(w.repo.Root, "backups", "move")); err == nil {
		t.Error("the extracted copy of the app's data was left behind")
	}
}

// TestMoveInterruptedOnceRecorded: an interrupt that comes when the move is through undoes nothing.
func TestMoveInterruptedOnceRecorded(t *testing.T) {
	w := newWorld(t)
	w.mustMove(move("vaultwarden", "nas"))
	fire, _ := interruptOn(t, w, "")
	w.onUnpublish = fire
	w.svc.Publish = publisher{w}
	w.mustMove(move("vaultwarden", "homeserver"))
	if !strings.Contains(w.out.String(), "The move itself is through: vaultwarden runs on this server") {
		t.Errorf("output:\n%s", w.out.String())
	}
	if !running(w.home, "vaultwarden") || w.state().Apps["vaultwarden"].On != "homeserver" {
		t.Errorf("recorded %+v", w.state().Apps)
	}
}
