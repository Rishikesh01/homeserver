package main

import (
	"bufio"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/Rishikesh01/homeserver/hsctl/internal/infra"
	"github.com/Rishikesh01/homeserver/hsctl/internal/prompt"
	"github.com/spf13/cobra"
)

// TestConfirmedEach: a move of several apps asks for each name a move wants, in turn, and runs
// again with every name given so far; without a terminal it says the whole --confirm to pass.
func TestConfirmedEach(t *testing.T) {
	// run wants "a" and then "b" confirmed, as a move of the apps a and b whose moves both ask.
	var runs []string
	run := func(confirm string) error {
		runs = append(runs, confirm)
		for _, want := range []string{"a", "b"} {
			if !slices.Contains(strings.Split(confirm, ","), want) {
				return &infra.ConfirmError{Want: want, Losses: []string{"the copy of " + want}}
			}
		}
		return nil
	}
	cmd := func(flag string) *cobra.Command {
		c := &cobra.Command{}
		c.Flags().String("confirm", "", "")
		if flag != "" {
			_ = c.Flags().Set("confirm", flag)
		}
		return c
	}
	at := func(typed string, interactive bool) *app {
		return &app{term: &prompt.Terminal{In: bufio.NewReader(strings.NewReader(typed)), Out: io.Discard,
			Interactive: func() bool { return interactive }}}
	}

	for _, c := range []struct {
		name, flag, typed string
		interactive       bool
		wantRuns          []string
		wantErr           string
	}{
		{"both typed in turn", "", "a\nb\n", true, []string{"", "a", "a,b"}, ""},
		{"one passed, the other typed", "b", "a\n", true, []string{"b", "b,a"}, ""},
		{"both passed", "a,b", "", false, []string{"a,b"}, ""},
		{"none passed, no terminal", "", "", false, []string{""}, "pass it as --confirm a)"},
		{"one passed, no terminal", "a", "", false, []string{"a"}, "pass it as --confirm a,b)"},
		{"the other name typed", "", "b\n", true, []string{""}, "not confirmed — nothing of a was deleted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			runs = nil
			err := at(c.typed, c.interactive).confirmedEach(cmd(c.flag), run)
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Errorf("err = %v, want %q", err, c.wantErr)
			}
			if !slices.Equal(runs, c.wantRuns) {
				t.Errorf("ran with %q, want %q", runs, c.wantRuns)
			}
		})
	}

	// A move that asks again for a name it was given is not asked about forever.
	runs = nil
	again := func(confirm string) error {
		runs = append(runs, confirm)
		return &infra.ConfirmError{Want: "a"}
	}
	var ce *infra.ConfirmError
	if err := at("a\na\n", true).confirmedEach(cmd(""), again); !errors.As(err, &ce) || len(runs) != 2 {
		t.Errorf("err = %v after runs %q", err, runs)
	}
}
