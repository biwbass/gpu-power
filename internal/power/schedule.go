package power

import (
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
)

// Window is a recurring maintenance wake: the VM is kept awake from each
// activation of a cron schedule for a fixed duration. It exists because the
// kubelet rotates its client certificate, and unattended upgrades and
// DaemonSet rollouts run, only while the VM is up (ADR 0001, "Long sleeps").
type Window struct {
	sched    cron.Schedule
	duration time.Duration
}

// ParseWindow parses a standard five-field cron expression. An empty
// expression or a zero duration means no maintenance window.
func ParseWindow(expr string, duration time.Duration) (*Window, error) {
	if expr == "" || duration <= 0 {
		return nil, nil
	}
	s, err := cron.ParseStandard(expr)
	if err != nil {
		return nil, fmt.Errorf("maintenance schedule %q: %w", expr, err)
	}
	return &Window{sched: s, duration: duration}, nil
}

// At reports whether t falls inside a window. If it does, the second value is
// when that window ends; if not, when the next one starts. A nil Window is
// never active and has no next start (the zero time).
func (w *Window) At(t time.Time) (active bool, boundary time.Time) {
	if w == nil {
		return false, time.Time{}
	}
	// The earliest activation that could still be running at t started no
	// earlier than t-duration. If it has started by t, we are inside it.
	if start := w.sched.Next(t.Add(-w.duration)); !start.After(t) {
		return true, start.Add(w.duration)
	}
	return false, w.sched.Next(t)
}
