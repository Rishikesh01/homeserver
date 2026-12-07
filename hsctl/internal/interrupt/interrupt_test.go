//go:build integration

package interrupt

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// TestOn: a signal runs everything that is said at that moment, the last said first, and exits
// with 130; what was taken back isn't run.
func TestOn(t *testing.T) {
	var order []string
	done := make(chan int, 1)
	exit = func(code int) { done <- code }
	defer func() { exit = os.Exit }()

	offFirst := On(func(os.Signal) { order = append(order, "first") })
	defer offFirst()
	offGone := On(func(os.Signal) { order = append(order, "taken back") })
	offLast := On(func(os.Signal) { order = append(order, "last") })
	defer offLast()
	offGone()

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 130 || len(order) != 2 || order[0] != "last" || order[1] != "first" {
			t.Errorf("exit %d after %v, want 130 after [last first]", code, order)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the signal wasn't handled")
	}
}

// TestStartAgain: something whose stop was still under way goes down after the first start; it's
// started again when that's seen.
func TestStartAgain(t *testing.T) {
	pause = time.Millisecond
	defer func() { pause = time.Second }()
	starts, checks := 0, 0
	err := StartAgain(func() error { starts++; return nil }, func() bool {
		checks++
		return checks != 3 // the stop that was under way lands at the third look
	})
	if err != nil || starts != 2 {
		t.Errorf("started %d times (%v), want twice: once, and again when it was found down", starts, err)
	}
}
