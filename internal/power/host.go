package power

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/biwbass/gpu-power/internal/proxmox"
)

// Stage 2 (bootstrap-device ADR 0003): once the VM has been asleep for
// HostIdleGrace, shut the Proxmox host down too, and wake it with
// Wake-on-LAN when work arrives.
//
//	asleep ─▶ host-stopping ─(API silent)─▶ host-off ─(work)─▶ host-waking ─(API answers)─▶ waking

func (r *Reconciler) hostStage() bool { return r.WOL != nil && r.Cfg.HostIdleGrace > 0 }

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// enterAsleep records the VM as asleep, starting the host idle clock.
func (s *step) enterAsleep() {
	s.v.State = StateAsleep
	s.v.Unschedulable = true
	s.v.clearAll()
	s.v.set(AnnoAsleepSince, s.now)
}

// ---- API answering ---------------------------------------------------------

// maybeHostOff runs while the VM is asleep and nothing wants it: once it has
// been asleep for HostIdleGrace and no other guest is running, shut the host
// down. next is the next maintenance window boundary.
func (s *step) maybeHostOff(next time.Time) (ctrl.Result, error) {
	r, cfg := s.r, s.r.Cfg
	wait := untilOrMax(s.now, next)
	if !r.hostStage() || s.maintenance() {
		// In maintenance the host is left as it is: someone is working on it.
		return requeue(wait), nil
	}
	since, ok := s.v.time(AnnoAsleepSince)
	if !ok {
		// Asleep from before stage 2 existed, or set by hand: start the
		// clock now.
		s.v.set(AnnoAsleepSince, s.now)
		if err := s.persist(); err != nil {
			return ctrl.Result{}, err
		}
		since = s.now
	}
	if left := cfg.HostIdleGrace - s.now.Sub(since); left > 0 {
		return requeue(minDuration(left, wait)), nil
	}

	guests, err := r.PVE.Guests(s.ctx)
	if err != nil {
		r.Metrics.ProxmoxErrors.WithLabelValues("guests").Inc()
		s.log().Info("cannot list the host's guests; leaving the host on", "error", err.Error())
		return requeue(maxPoll), nil
	}
	var others []string
	for _, g := range guests {
		if g.Status != "stopped" && !(g.Kind == "qemu" && g.VMID == cfg.VMID) {
			others = append(others, fmt.Sprintf("%s %d (%s)", g.Kind, g.VMID, g.Status))
		}
	}
	if len(others) > 0 {
		if !r.hostBusyNoted {
			r.hostBusyNoted = true
			r.event(s.ctx, s.node, corev1.EventTypeNormal, "HostBusy",
				"Leaving the Proxmox host on: other guests are running: %s", strings.Join(others, ", "))
		}
		return requeue(maxPoll), nil
	}
	r.hostBusyNoted = false

	if cfg.ObserveOnly {
		s.log().Info("observe-only: would shut the Proxmox host down now; resetting the host idle clock instead")
		s.v.set(AnnoAsleepSince, s.now)
		return requeue(soon), s.persist()
	}

	s.v.State = StateHostStopping
	s.v.clearAll()
	s.v.set(AnnoHostShutdownStarted, s.now)
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	r.downPolls = 0
	if err := r.PVE.ShutdownHost(s.ctx); err != nil {
		r.Metrics.ProxmoxErrors.WithLabelValues("host_shutdown").Inc()
		return s.hostShutdownFailed("the host shutdown call failed: " + err.Error())
	}
	r.event(s.ctx, s.node, corev1.EventTypeNormal, "HostStopping",
		"VM asleep since %s; asked Proxmox to shut the host down", since.UTC().Format(time.RFC3339))
	return requeue(shortPoll), nil
}

func (s *step) hostShutdownFailed(reason string) (ctrl.Result, error) {
	s.enterAsleep()
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	s.r.Metrics.HostShutdownFailures.Inc()
	s.r.event(s.ctx, s.node, corev1.EventTypeWarning, "HostShutdownFailed", "Proxmox host left on: %s", reason)
	return requeue(soon), nil
}

// hostStillUp runs while host-stopping and the API still answers. Proxmox
// keeps serving the API for a while during its own shutdown.
func (s *step) hostStillUp() (ctrl.Result, error) {
	s.r.downPolls = 0
	started, ok := s.v.time(AnnoHostShutdownStarted)
	if ok && s.now.Sub(started) <= s.r.Cfg.HostShutdownTimeout {
		return requeue(shortPoll), nil
	}
	return s.hostShutdownFailed(fmt.Sprintf("the API still answers %s after the shutdown call",
		s.now.Sub(started).Round(time.Second)))
}

// hostBack runs when the API answers in host-off or host-waking: our
// Wake-on-LAN worked, or someone powered the host on. Hand over to the VM
// path from here.
func (s *step) hostBack() (ctrl.Result, error) {
	r := s.r
	started, waking := s.v.time(AnnoHostWakeStarted)
	reason, _ := s.wantAwake()
	took := time.Duration(0)
	if waking {
		took = s.now.Sub(started)
		r.Metrics.LastHostWakeSeconds.Set(took.Seconds())
	}

	if waking || reason != "" || s.vm == proxmox.StatusRunning {
		s.v.State = StateWaking
		s.v.Unschedulable = true
		s.v.clearAll()
		if !waking {
			started = s.now
		}
		// The wake covers the host too, so it counts from the first packet.
		s.v.set(AnnoWakeStarted, started)
		// With onboot=1 Proxmox starts the VM by itself. Give it startRetry
		// before the waking path sends start.
		r.lastStart = s.now
	} else {
		s.enterAsleep()
	}
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	r.lastWOL, r.hostWakeTimeoutFor = time.Time{}, time.Time{}
	if waking {
		r.event(s.ctx, s.node, corev1.EventTypeNormal, "HostUp", "Proxmox host answered %s after Wake-on-LAN", took.Round(time.Second))
	} else {
		r.event(s.ctx, s.node, corev1.EventTypeNormal, "HostUp", "Proxmox host is back on without a wake from gpu-power")
	}
	return requeue(soon), nil
}

// ---- API not answering ------------------------------------------------------

// whileUnreachable runs when the Proxmox API gives no answer at all. In the
// host states that is expected. Anywhere else the host went down by itself
// (a power cut, a person), and Wake-on-LAN is how it comes back.
func (s *step) whileUnreachable(apiErr error) (ctrl.Result, error) {
	r := s.r
	switch s.v.State {
	case StateHostStopping:
		r.downPolls++
		if r.downPolls < hostDownPolls {
			return requeue(shortPoll), nil
		}
		started, _ := s.v.time(AnnoHostShutdownStarted)
		s.v.State = StateHostOff
		s.v.clearAll()
		if err := s.persist(); err != nil {
			return ctrl.Result{}, err
		}
		r.event(s.ctx, s.node, corev1.EventTypeNormal, "HostOff",
			"Proxmox host is off; the API stopped answering within %s of the shutdown call", s.now.Sub(started).Round(time.Second))
		return requeue(soon), nil

	case StateHostOff:
		if reason, next := s.wantAwake(); reason != "" {
			return s.startHostWake(reason)
		} else {
			return requeue(untilOrMax(s.now, next)), nil
		}

	case StateHostWaking:
		if s.maintenance() {
			// The hold arrived mid-wake: stop sending magic packets.
			s.v.State = StateHostOff
			s.v.clearAll()
			if err := s.persist(); err != nil {
				return ctrl.Result{}, err
			}
			r.lastWOL, r.hostWakeTimeoutFor = time.Time{}, time.Time{}
			r.event(s.ctx, s.node, corev1.EventTypeNormal, "HostWakeCancelled",
				"%s=%s is set; no more Wake-on-LAN", AnnoHold, HoldMaintenance)
			return requeue(soon), nil
		}
		return s.resendWake()

	default:
		r.Metrics.ProxmoxErrors.WithLabelValues("status").Inc()
		if r.apiDownSince.IsZero() {
			r.apiDownSince = s.now
			s.log().Info("Proxmox API is not answering", "error", apiErr.Error())
		}
		reason, _ := s.wantAwake()
		if reason == "" || r.WOL == nil || s.now.Sub(r.apiDownSince) < hostDownGrace {
			return requeue(unreachablePoll), nil
		}
		return s.startHostWake(fmt.Sprintf("%s, and the Proxmox API has not answered since %s",
			reason, r.apiDownSince.UTC().Format(time.RFC3339)))
	}
}

func (s *step) startHostWake(reason string) (ctrl.Result, error) {
	if s.r.WOL == nil {
		s.log().Info("the host is off and work is waiting, but Wake-on-LAN is not configured", "reason", reason)
		return requeue(maxPoll), nil
	}
	s.v.State = StateHostWaking
	s.v.Unschedulable = true
	s.v.clearAll()
	s.v.set(AnnoHostWakeStarted, s.now)
	if err := s.persist(); err != nil {
		return ctrl.Result{}, err
	}
	s.r.apiDownSince = time.Time{}
	s.r.event(s.ctx, s.node, corev1.EventTypeNormal, "HostWaking", "Sending Wake-on-LAN to the Proxmox host: %s", reason)
	s.r.lastWOL = time.Time{}
	return s.resendWake()
}

// resendWake sends a magic packet every wolResend, slowing to wolResendSlow
// after HostWakeTimeout. It never gives up: something is waiting for the GPU.
func (s *step) resendWake() (ctrl.Result, error) {
	r := s.r
	started, _ := s.v.time(AnnoHostWakeStarted)
	late := !started.IsZero() && s.now.Sub(started) > r.Cfg.HostWakeTimeout
	if late && !r.hostWakeTimeoutFor.Equal(started) {
		r.hostWakeTimeoutFor = started
		r.Metrics.HostWakeTimeouts.Inc()
		r.event(s.ctx, s.node, corev1.EventTypeWarning, "HostWakeSlow",
			"Proxmox host has not answered %s after Wake-on-LAN; still sending", s.now.Sub(started).Round(time.Second))
	}
	every := wolResend
	if late {
		every = wolResendSlow
	}
	if r.lastWOL.IsZero() || s.now.Sub(r.lastWOL) >= every {
		r.lastWOL = s.now
		if r.Cfg.ObserveOnly {
			s.log().Info("observe-only: would send Wake-on-LAN")
		} else if err := r.WOL.Wake(s.ctx); err != nil {
			r.Metrics.WOLErrors.Inc()
			s.log().Info("Wake-on-LAN send failed", "error", err.Error())
		}
	}
	return requeue(shortPoll), nil
}
