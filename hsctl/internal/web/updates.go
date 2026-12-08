package web

import (
	"fmt"
	"github.com/Rishikesh01/homeserver/hsctl/internal/relocate"
	"net/http"
	"time"

	"github.com/Rishikesh01/homeserver/hsctl/internal/updates"
)

// The Updates page: the CLI's update checker as a dashboard page. A check runs
// in-process (same code path as `hsctl updates`) and streams row-by-row into
// the page, then the parsed results render as a table with per-app buttons.
// Applying runs `hsctl updates --apply <name> --yes` as a job, exactly like the
// Command Center runs commands — and <name> must match a container from the
// last check (or "all"), so the browser still can't smuggle arbitrary args.

// updatesRow is one updates.Status prepared for the template.
type updatesRow struct {
	updates.Status
	Major bool // major upgrade — "all" skips it; per-app button warns hard
}

type updatesData struct {
	Busy, JobID string
	Checked     bool // a check has run since the dashboard started
	Age         string
	Rows        []updatesRow
	StaleN      int
	RoutineN    int // what "apply all routine" would cover
	// Away are the apps on another server, which the updates don't reach: "vaultwarden (on nas)".
	Away []string
}

// setUpdateStatuses caches check results for the page; nil clears the cache
// (after an apply, the last check no longer reflects reality).
func (s *Server) setUpdateStatuses(sts []updates.Status) {
	s.updMu.Lock()
	s.updSt, s.updAt = sts, time.Now()
	s.updMu.Unlock()
}

func (s *Server) updateStatuses() ([]updates.Status, time.Time) {
	s.updMu.Lock()
	defer s.updMu.Unlock()
	return s.updSt, s.updAt
}

func (s *Server) handleUpdatesPage(w http.ResponseWriter, r *http.Request) {
	sts, at := s.updateStatuses()
	d := updatesData{Checked: sts != nil}
	d.Busy, d.JobID = s.busyNote()
	for _, at := range s.Move.Where() {
		if at.On != relocate.Home {
			d.Away = append(d.Away, at.App+" (on "+at.On+")")
		}
	}
	if d.Checked {
		d.Age = fmt.Sprintf("%d min ago", int(time.Since(at).Minutes()))
	}
	for _, st := range sts {
		row := updatesRow{Status: st}
		if st.Newer != "" {
			row.Major = st.Major()
		}
		if st.Stale {
			d.StaleN++
			if !row.Major {
				d.RoutineN++
			}
		}
		d.Rows = append(d.Rows, row)
	}
	render(w, updatesTmpl, d)
}

// handleUpdatesCheck streams a live check into the page and caches the result.
func (s *Server) handleUpdatesCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	s.Log.Info("update check", "from", remoteIP(r))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	fl, _ := w.(http.Flusher)
	fw := flushWriter{w: w, f: fl}
	fmt.Fprintf(fw, "checking each app against its registry — this takes a little while…\n\n")
	sts, err := s.Updates.Check(func(st updates.Status) {
		fmt.Fprintf(fw, "%-16s %s\n", st.Container, st.State)
	})
	if err != nil {
		fmt.Fprintf(fw, "\ncheck failed: %v\n", err)
		return
	}
	s.setUpdateStatuses(sts)
	fmt.Fprintf(fw, "\n[done]\n")
}

// handleUpdatesApply applies one app's update (or "all" routine ones) as a dashboard job that
// re-execs the CLI; the page follows its output.
func (s *Server) handleUpdatesApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	name := r.FormValue("name")
	valid := name == "all"
	sts, _ := s.updateStatuses()
	for _, st := range sts {
		if st.Container == name && st.Stale {
			valid = true
		}
	}
	if !valid {
		http.Error(w, "unknown app or nothing to apply — run a check first", http.StatusNotFound)
		return
	}
	// Applying pulls images and restarts services, so it runs as a job, which takes the shared
	// operation lock: it can't overlap a backup, a restore or any other operation.
	title := "Update " + name
	if name == "all" {
		title = "Apply all routine updates"
	}
	j, ok := s.startJob(w, r, "updates-apply", title, []string{"updates", "--apply", name, "--yes"})
	if !ok {
		return
	}
	s.updMu.Lock()
	s.updSt, s.updAt = nil, time.Time{}
	s.updMu.Unlock()
	writeJobID(w, j)
}

// flushWriter writes to the HTTP response and flushes after each chunk, so the browser
// sees command output live instead of buffered until the end.
type flushWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (fw flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}
