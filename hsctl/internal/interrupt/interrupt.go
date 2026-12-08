// Package interrupt is the one place hsctl hears that it is told to stop (Ctrl-C, a terminal
// closing, systemd ending the run) while it has something to put right first: an app it stopped
// on purpose, a plaintext copy of an app's data in a scratch folder.
//
// Whoever has such a thing says so with On, and takes it back when the stretch is over. A signal
// runs everything that is said at that moment, the last said first, and then exits. One listener
// for all of them, so that a signal is never taken by one part that then leaves another's work
// undone — a backup inside a move has a stopped Vaultwarden, a fetched copy and a stopped app to
// see to at once.
package interrupt

import (
	"errors"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

var (
	mu   sync.Mutex
	todo []*func(os.Signal)
	sigs chan os.Signal
	// exit ends the process; a test puts its own in.
	exit = os.Exit
)

// Signals are the signals that end a run and that this process doesn't ignore. Asking to be
// notified of one switches it back on: a run started under nohup, which has the hangup ignored,
// must go on past its terminal closing, as it would without a handler.
func Signals() []os.Signal {
	var out []os.Signal
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			out = append(out, sig)
		}
	}
	return out
}

// On has fn run when the process is told to stop, before it exits (with 130), until the function
// it returns is called. fn runs beside whatever the process was doing, which goes on until the exit.
func On(fn func(os.Signal)) (off func()) {
	mu.Lock()
	defer mu.Unlock()
	if sigs == nil {
		sigs = make(chan os.Signal, 1)
		go listen(sigs)
	}
	if len(todo) == 0 {
		signal.Notify(sigs, Signals()...)
	}
	entry := &fn
	todo = append(todo, entry)
	return func() {
		mu.Lock()
		defer mu.Unlock()
		for i, e := range todo {
			if e == entry {
				todo = append(todo[:i], todo[i+1:]...)
				break
			}
		}
		if len(todo) == 0 {
			// Nothing to put right any more: the signals do again what they do by default.
			signal.Stop(sigs)
		}
	}
}

func listen(c chan os.Signal) {
	for sig := range c {
		mu.Lock()
		run := append([]*func(os.Signal){}, todo...)
		mu.Unlock()
		// With nothing said any more — the last was taken back as the signal came — the signal
		// still means what it meant: the process ends.
		for i := len(run) - 1; i >= 0; i-- {
			(*run[i])(sig)
		}
		exit(130)
	}
}

// StartAgain starts something that was stopped on purpose, and makes sure it stays started. A
// stop that was still under way when the interrupt came isn't cancelled by it: the container is
// "running" for the seconds Docker gives it to end, the start is then a no-op, and it goes down
// after hsctl has left. So for as long as such a stop can take, it's started again whenever it's
// found not running.
func StartAgain(start func() error, running func() bool) error {
	err := start()
	for i := 0; i < stopGrace; i++ {
		time.Sleep(pause)
		if !running() {
			err = start()
		}
	}
	return err
}

// stopGrace is a little over the seconds Docker gives a container to stop (10 by default).
const stopGrace = 12

var pause = time.Second

// ErrStopped is what an operation that watches for interrupts (Watch) returns for having been
// told to stop: it has undone what it had begun.
var ErrStopped = errors.New("interrupted")

// Watch is for an operation with a stretch that mustn't be cut off inside a step — a half-made
// copy, a service stopped in one place and not yet started in the other — and that knows best
// how to undo it. Its handler (On) only raises the watch and waits (Settle); the operation looks
// at it between steps, undoes what it has done the way it does after any failure, and returns.
//
// The operation says which phase it is in with Enter, so that the handler knows what the
// interrupt met: a phase it can deal with by itself, or one the operation has to unwind.
type Watch struct {
	mu     sync.Mutex
	raised bool
	phase  int
}

// Enter moves the operation into phase and reports true — unless it was told to stop: then the
// phase stays what the handler saw, and the operation must not go on.
func (w *Watch) Enter(phase int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.raised {
		return false
	}
	w.phase = phase
	return true
}

// Stopped reports whether the operation was told to stop.
func (w *Watch) Stopped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.raised
}

// Raise is the handler's: it marks the operation as told to stop and returns the phase it is in.
func (w *Watch) Raise() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.raised = true
	return w.phase
}

// Grace is how long the operation's caller gets to print how it ended before the process exits.
var Grace = 2 * time.Second

// Settle is the handler waiting for the operation to have unwound and returned (it closes ended
// on its way out), and a moment more for what it returned to be printed.
func Settle(ended <-chan struct{}) {
	<-ended
	time.Sleep(Grace)
}
