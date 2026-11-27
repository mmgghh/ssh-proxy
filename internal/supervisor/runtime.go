// Package supervisor manages the lifecycle and observed state of SSH tunnels.
package supervisor

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

var (
	ErrAuthentication = errors.New("SSH authentication failed")
	ErrHostKey        = errors.New("SSH host key verification failed")
	ErrConfiguration  = errors.New("invalid SSH configuration")
	ErrForward        = errors.New("SSH forward setup failed")
)

// Session owns a ready tunnel. Close synchronously stops and reaps it,
// including when Done has already reported an exit.
type Session interface {
	Done() <-chan error
	Close()
}

// AllocatedPortsSession reports the assigned ports of remote forwards that
// requested port zero, keyed by their index in the effective forward list.
type AllocatedPortsSession interface {
	Session
	AllocatedPorts() map[int]uint16
}

// Transport starts a tunnel and reports success when all selected forwards
// are ready. Start must honor cancellation and clean up unsuccessful starts.
type Transport interface {
	Start(context.Context, profile.ID, profile.Effective) (Session, error)
}

type Clock interface {
	Now() time.Time
	NewTimer(time.Duration) Timer
}

type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

type systemClock struct{}
type systemTimer struct{ *time.Timer }

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) NewTimer(delay time.Duration) Timer {
	return systemTimer{time.NewTimer(delay)}
}

func (t systemTimer) C() <-chan time.Time { return t.Timer.C }

type State string

const (
	StateOff      State = "off"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateBackoff  State = "backoff"
	StateStopping State = "stopping"
	StateFailed   State = "failed"
)

type Health string

const (
	HealthDisabled  Health = "disabled"
	HealthUnknown   Health = "unknown"
	HealthHealthy   Health = "healthy"
	HealthUnhealthy Health = "unhealthy"
)

// Failure describes a fixed error category safe to publish in status and
// history. Transport and probe error text stays private.
type Failure string

const (
	FailureNone           Failure = ""
	FailureAuthentication Failure = "authentication"
	FailureHostKey        Failure = "host_key"
	FailureConfiguration  Failure = "configuration"
	FailureTransport      Failure = "transport"
	FailureForward        Failure = "forward"
	FailureSourceMissing  Failure = "source_missing"
	FailureProbe          Failure = "probe"
)

type Status struct {
	ID        profile.ID `json:"id"`
	DesiredOn bool       `json:"desired_on"`
	State     State      `json:"state"`
	Health    Health     `json:"health"`
	LastError Failure    `json:"last_error"`
	RetryAt   time.Time  `json:"retry_at"`
}

type Event struct {
	At      time.Time `json:"at"`
	State   State     `json:"state"`
	Health  Health    `json:"health"`
	Failure Failure   `json:"failure"`
}

// Probe checks the application endpoint and must honor context cancellation.
type Probe func(context.Context, profile.ProbePolicy) error

type RuntimeOptions struct {
	Clock        Clock
	Probe        Probe
	Jitter       func() float64 // Samples [0, 1]. Must support concurrent use across profiles.
	HistoryLimit int
}

// Runtime owns at most one connection attempt or session for a profile.
type Runtime struct {
	id        profile.ID
	transport Transport
	opts      RuntimeOptions

	control sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}

	mu             sync.Mutex
	status         Status
	allocatedPorts map[int]uint16
	commands       []string
	history        []Event
}

func NewRuntime(id profile.ID, transport Transport, opts RuntimeOptions) *Runtime {
	if opts.Clock == nil {
		opts.Clock = systemClock{}
	}
	if opts.Probe == nil {
		opts.Probe = probeEndpoint
	}
	if opts.Jitter == nil {
		opts.Jitter = rand.New(rand.NewSource(time.Now().UnixNano())).Float64
	}
	if opts.HistoryLimit <= 0 {
		opts.HistoryLimit = 32
	}
	return &Runtime{
		id: id, transport: transport, opts: opts,
		status: Status{ID: id, State: StateOff, Health: HealthDisabled},
	}
}

// Start transfers ownership of an effective settings snapshot. Startup runs
// asynchronously and repeated calls while desired-on preserve the snapshot.
func (r *Runtime) Start(settings profile.Effective) {
	r.control.Lock()
	defer r.control.Unlock()
	if !r.Status().DesiredOn {
		r.start(settings)
	}
}

// Reconnect reaps the old attempt before starting a new snapshot asynchronously.
func (r *Runtime) Reconnect(settings profile.Effective) {
	r.control.Lock()
	defer r.control.Unlock()
	r.stop(true)
	r.start(settings)
}

// Off cancels startup, probes and retries and waits for owned resources to close.
func (r *Runtime) Off() {
	r.control.Lock()
	defer r.control.Unlock()
	r.stop(false)
	r.update(func(status *Status) {
		status.DesiredOn = false
		status.State = StateOff
		status.Health = HealthDisabled
		status.RetryAt = time.Time{}
	})
}

// Missing exposes that an enabled profile's imported source needs review.
func (r *Runtime) Missing() {
	r.control.Lock()
	defer r.control.Unlock()
	r.stop(true)
	r.update(func(status *Status) {
		r.commands = nil
		status.DesiredOn = true
		status.State = StateFailed
		status.Health = HealthDisabled
		status.LastError = FailureSourceMissing
		status.RetryAt = time.Time{}
	})
}

func (r *Runtime) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Snapshot returns the status and a private copy of the running session's ports.
func (r *Runtime) Snapshot() (Status, map[int]uint16) {
	status, ports, _ := r.snapshot()
	return status, ports
}

func (r *Runtime) snapshot() (Status, map[int]uint16, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ports map[int]uint16
	if r.status.State == StateRunning {
		ports = cloneAllocatedPorts(r.allocatedPorts)
	}
	return r.status, ports, append([]string(nil), r.commands...)
}

// History returns retained events in chronological order.
func (r *Runtime) History() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.history...)
}

func (r *Runtime) start(settings profile.Effective) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.cancel, r.done = cancel, done
	r.update(func(status *Status) {
		*status = Status{ID: r.id, DesiredOn: true, State: StateStarting, Health: initialHealth(settings.Policy.Probe)}
	})
	go func() {
		defer close(done)
		r.run(ctx, settings)
	}()
}

func (r *Runtime) stop(desiredOn bool) {
	if r.cancel == nil {
		return
	}
	r.mu.Lock()
	r.cancel()
	next := r.status
	next.DesiredOn = desiredOn
	next.State = StateStopping
	next.Health = HealthDisabled
	next.RetryAt = time.Time{}
	r.record(next)
	r.mu.Unlock()
	<-r.done
	r.cancel, r.done = nil, nil
}

func (r *Runtime) update(change func(*Status)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.status
	change(&next)
	r.record(next)
}

func (r *Runtime) publish(ctx context.Context, state State, health Health, failure Failure, retryAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() == nil {
		r.record(Status{
			ID: r.id, DesiredOn: true, State: state, Health: health,
			LastError: failure, RetryAt: retryAt,
		})
	}
}

// record requires mu and preserves the existing event when the status is unchanged.
func (r *Runtime) record(next Status) {
	if next.State == StateStarting {
		r.commands = nil
	}
	if next == r.status {
		return
	}
	if next.State != StateRunning {
		r.allocatedPorts = nil
	}
	r.status = next
	event := Event{At: r.opts.Clock.Now(), State: next.State, Health: next.Health, Failure: next.LastError}
	if len(r.history) == r.opts.HistoryLimit {
		copy(r.history, r.history[1:])
		r.history[len(r.history)-1] = event
		return
	}
	r.history = append(r.history, event)
}

func initialHealth(probe *profile.ProbePolicy) Health {
	if probe == nil {
		return HealthDisabled
	}
	return HealthUnknown
}

func (r *Runtime) run(ctx context.Context, settings profile.Effective) {
	retry := settings.Policy.Retry
	backoff := retry.InitialDelay
	health := initialHealth(settings.Policy.Probe)
	for ctx.Err() == nil {
		session, err := r.startAttempt(ctx, settings)
		if session != nil {
			if err == nil && ctx.Err() == nil {
				startedAt := r.opts.Clock.Now()
				r.captureAllocatedPorts(ctx, session)
				var endedAt time.Time
				endedAt, err = r.monitor(ctx, session, settings.Policy.Probe)
				if endedAt.Sub(startedAt) >= retry.StableAfter {
					backoff = retry.InitialDelay
				}
			}
			session.Close()
		}
		if ctx.Err() != nil {
			return
		}
		failure := classify(err)
		if !retry.Enabled || (failure != FailureTransport && failure != FailureForward) {
			r.publish(ctx, StateFailed, health, failure, time.Time{})
			return
		}

		delay := backoff
		if retry.Jitter > 0 {
			delay = jitterDelay(backoff, retry.MaxDelay, retry.Jitter, r.opts.Jitter())
		}
		deadline := r.opts.Clock.Now().Add(delay)
		timer := r.opts.Clock.NewTimer(delay)
		r.publish(ctx, StateBackoff, health, failure, deadline)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
		if backoff > retry.MaxDelay/2 {
			backoff = retry.MaxDelay
		} else {
			backoff *= 2
		}
		r.publish(ctx, StateStarting, health, failure, time.Time{})
	}
}

func (r *Runtime) captureAllocatedPorts(ctx context.Context, session Session) {
	reporter, ok := session.(AllocatedPortsSession)
	if !ok {
		return
	}
	ports := cloneAllocatedPorts(reporter.AllocatedPorts())
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() == nil {
		// Snapshot exposes these ports when monitor publishes StateRunning.
		r.allocatedPorts = ports
	}
}

func cloneAllocatedPorts(ports map[int]uint16) map[int]uint16 {
	if len(ports) == 0 {
		return nil
	}
	copy := make(map[int]uint16, len(ports))
	for index, port := range ports {
		copy[index] = port
	}
	return copy
}

func classify(err error) Failure {
	switch {
	case errors.Is(err, ErrAuthentication):
		return FailureAuthentication
	case errors.Is(err, ErrHostKey):
		return FailureHostKey
	case errors.Is(err, ErrConfiguration):
		return FailureConfiguration
	case errors.Is(err, ErrForward):
		return FailureForward
	default:
		return FailureTransport
	}
}

func jitterDelay(base, max time.Duration, fraction, sample float64) time.Duration {
	scaled := float64(base) * (1 + fraction*(2*sample-1))
	if scaled >= float64(max) {
		return max
	}
	if scaled < 1 {
		return 1
	}
	return time.Duration(scaled)
}
