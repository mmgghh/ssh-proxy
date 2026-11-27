package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func TestRuntimeBackoffCapAndStableReset(t *testing.T) {
	clock := newTestClock()
	session := newTestSession()
	calls := make(chan profile.Effective, 6)
	attempts := 0
	settings := testSettings()
	settings.Policy.Retry.Jitter = 0.5
	transport := testTransport(func(_ context.Context, _ profile.ID, got profile.Effective) (Session, error) {
		attempts++
		calls <- got
		if attempts == 4 {
			return session, nil
		}
		return nil, errors.New("private transport output")
	})
	runtime := NewRuntime("alpha", transport, RuntimeOptions{Clock: clock, Jitter: func() float64 { return 1 }, HistoryLimit: 3})
	t.Cleanup(runtime.Off)
	runtime.Start(settings)

	awaitStatus(t, runtime, StateBackoff)
	updated := settings
	updated.Policy.Keepalive.Interval = time.Minute
	runtime.Start(updated)
	for _, delay := range []time.Duration{1500 * time.Millisecond, 3 * time.Second, 4 * time.Second} {
		status := awaitStatus(t, runtime, StateBackoff)
		if status.LastError != FailureTransport || !status.RetryAt.Equal(clock.Now().Add(delay)) {
			t.Fatalf("retry status %+v, want deadline %v", status, clock.Now().Add(delay))
		}
		clock.Advance(delay)
	}
	awaitStatus(t, runtime, StateRunning)
	clock.Advance(settings.Policy.Retry.StableAfter)
	session.done <- errors.New("private session output")
	status := awaitStatus(t, runtime, StateBackoff)
	if want := clock.Now().Add(1500 * time.Millisecond); !status.RetryAt.Equal(want) {
		t.Fatalf("retry deadline %v, want %v after stable session", status.RetryAt, want)
	}
	clock.Advance(1500 * time.Millisecond)
	for count := 0; count < 5; count++ {
		if got := receive(t, calls); got.Policy.Keepalive != settings.Policy.Keepalive {
			t.Fatalf("policy changed on retry: %+v", got.Policy)
		}
	}
	awaitStatus(t, runtime, StateBackoff)
	runtime.Off()
	clock.Advance(time.Hour)
	if len(calls) != 0 || runtime.Status().State != StateOff {
		t.Fatalf("off did not cancel retry: %+v", runtime.Status())
	}
	history := runtime.History()
	if len(history) != 3 || history[2].State != StateOff {
		t.Fatalf("history after off = %+v", history)
	}
}

func TestRuntimeCancelsAndReapsBeforeReconnect(t *testing.T) {
	old := newTestSession()
	started := make(chan profile.ID, 2)
	canceled := make(chan struct{})
	release := make(chan struct{})
	newSession := newTestSession()
	transport := testTransport(func(ctx context.Context, id profile.ID, settings profile.Effective) (Session, error) {
		started <- id
		if settings.Connection.Host == "replacement.example" {
			select {
			case <-old.closed:
			default:
				return nil, errors.New("previous session still owned")
			}
			return newSession, nil
		}
		<-ctx.Done()
		close(canceled)
		<-release
		return old, nil
	})
	runtime := NewRuntime("alpha", transport, RuntimeOptions{})
	runtime.Start(testSettings())
	receive(t, started)
	if got := runtime.Status().State; got != StateStarting {
		t.Fatalf("state during startup = %s", got)
	}
	settings := testSettings()
	settings.Connection.Host = "replacement.example"
	reconnected := make(chan struct{})
	go func() {
		runtime.Reconnect(settings)
		close(reconnected)
	}()
	receive(t, canceled)
	if len(started) != 0 {
		t.Error("replacement started before canceled attempt returned")
	}
	close(release)
	receive(t, reconnected)
	t.Cleanup(runtime.Off)
	receive(t, started)
	awaitStatus(t, runtime, StateRunning)
	runtime.Off()
	receive(t, newSession.closed)
}

func TestRuntimeOffCancelsStartupIndependently(t *testing.T) {
	clock := newTestClock()
	started := make(chan profile.ID, 1)
	session := newTestSession()
	transport := testTransport(func(ctx context.Context, id profile.ID, _ profile.Effective) (Session, error) {
		if id == "beta" {
			return session, nil
		}
		started <- id
		<-ctx.Done()
		return nil, ctx.Err()
	})
	alpha := NewRuntime("alpha", transport, RuntimeOptions{Clock: clock})
	beta := NewRuntime("beta", transport, RuntimeOptions{Clock: clock})
	t.Cleanup(alpha.Off)
	t.Cleanup(beta.Off)
	alpha.Start(testSettings())
	beta.Start(testSettings())
	receive(t, started)
	awaitStatus(t, beta, StateRunning)
	alpha.Off()
	clock.Advance(time.Hour)
	if status := alpha.Status(); status.DesiredOn || status.State != StateOff || status.LastError != FailureNone {
		t.Fatalf("alpha status after off = %+v", status)
	}
	if status := beta.Status(); !status.DesiredOn || status.State != StateRunning {
		t.Fatalf("beta status after alpha off = %+v", status)
	}
}

func TestRuntimeStopsForOperatorActions(t *testing.T) {
	for _, test := range []struct {
		err  error
		want Failure
	}{
		{ErrAuthentication, FailureAuthentication},
		{ErrHostKey, FailureHostKey},
		{ErrConfiguration, FailureConfiguration},
	} {
		t.Run(string(test.want), func(t *testing.T) {
			clock := newTestClock()
			started := make(chan struct{}, 2)
			transport := testTransport(func(context.Context, profile.ID, profile.Effective) (Session, error) {
				started <- struct{}{}
				return nil, fmt.Errorf("private output: %w", test.err)
			})
			runtime := NewRuntime("alpha", transport, RuntimeOptions{Clock: clock})
			t.Cleanup(runtime.Off)
			runtime.Start(testSettings())
			receive(t, started)
			status := awaitStatus(t, runtime, StateFailed)
			if !status.DesiredOn || status.LastError != test.want || !status.RetryAt.IsZero() {
				t.Fatalf("operator-action status = %+v", status)
			}
			clock.Advance(time.Hour)
			if len(started) != 0 {
				t.Fatal("unexpected retry for operator-action failure")
			}
		})
	}
}

func TestRuntimeForwardFailureHonorsRetryPolicy(t *testing.T) {
	for _, test := range []struct {
		name  string
		retry bool
		want  State
	}{
		{"retry", true, StateBackoff},
		{"disabled", false, StateFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := NewRuntime("alpha", testTransport(func(context.Context, profile.ID, profile.Effective) (Session, error) {
				return nil, fmt.Errorf("private forward output: %w", ErrForward)
			}), RuntimeOptions{Clock: newTestClock()})
			t.Cleanup(runtime.Off)
			settings := testSettings()
			settings.Policy.Retry.Enabled = test.retry
			runtime.Start(settings)
			status := awaitStatus(t, runtime, test.want)
			if status.LastError != FailureForward || status.RetryAt.IsZero() == test.retry {
				t.Fatalf("forward failure status = %+v", status)
			}
		})
	}
}

type testTransport func(context.Context, profile.ID, profile.Effective) (Session, error)

func (f testTransport) Start(ctx context.Context, id profile.ID, settings profile.Effective) (Session, error) {
	return f(ctx, id, settings)
}

type testSession struct {
	done   chan error
	closed chan struct{}
}

func newTestSession() *testSession {
	return &testSession{done: make(chan error, 1), closed: make(chan struct{})}
}

func (s *testSession) Done() <-chan error { return s.done }
func (s *testSession) Close()             { close(s.closed) }

func testSettings() profile.Effective {
	settings := profile.Effective{Policy: profile.DefaultPolicy()}
	settings.Policy.Retry.Jitter = 0
	settings.Policy.Retry.MaxDelay = 4 * time.Second
	return settings
}

func receive[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for test signal")
		var zero T
		return zero
	}
}

func awaitStatus(t *testing.T, runtime *Runtime, want State) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		status := runtime.Status()
		if status.State == want && (want != StateBackoff || status.RetryAt.After(runtime.opts.Clock.Now())) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %+v, want %s", status, want)
		}
		time.Sleep(time.Millisecond)
	}
}

type testClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*testTimer]time.Time
}

type testTimer struct {
	clock *testClock
	ch    chan time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Unix(100, 0), timers: make(map[*testTimer]time.Time)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) NewTimer(delay time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &testTimer{clock: c, ch: make(chan time.Time, 1)}
	c.timers[timer] = c.now.Add(delay)
	return timer
}

func (c *testClock) Advance(delay time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(delay)
	for timer, deadline := range c.timers {
		if !c.now.Before(deadline) {
			delete(c.timers, timer)
			timer.ch <- c.now
		}
	}
}

func (t *testTimer) C() <-chan time.Time { return t.ch }

func (t *testTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	_, exists := t.clock.timers[t]
	delete(t.clock.timers, t)
	return exists
}

func TestRuntimeProbeTimeoutThresholdAndRecovery(t *testing.T) {
	clock := newTestClock()
	session := newTestSession()
	probes := make(chan context.Context, 3)
	results := make(chan error, 1)
	runtime := NewRuntime("alpha", testTransport(func(context.Context, profile.ID, profile.Effective) (Session, error) {
		return session, nil
	}), RuntimeOptions{
		Clock: clock,
		Probe: func(ctx context.Context, _ profile.ProbePolicy) error {
			probes <- ctx
			select {
			case err := <-results:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	t.Cleanup(runtime.Off)
	settings := testSettings()
	settings.Policy.Probe = &profile.ProbePolicy{
		Interval: 5 * time.Second, Timeout: 2 * time.Second, FailureThreshold: 2,
	}
	runtime.Start(settings)

	for _, want := range []Health{HealthUnknown, HealthUnhealthy} {
		ctx := receive(t, probes)
		clock.Advance(2 * time.Second)
		receive(t, ctx.Done())
		awaitTimer(t, clock, clock.Now().Add(5*time.Second))
		status := runtime.Status()
		if status.State != StateRunning || status.Health != want {
			t.Fatalf("status after probe timeout = %+v, want running with %s health", status, want)
		}
		clock.Advance(5 * time.Second)
	}
	receive(t, probes)
	results <- nil
	awaitTimer(t, clock, clock.Now().Add(5*time.Second))
	if status := runtime.Status(); status.State != StateRunning || status.Health != HealthHealthy || status.LastError != FailureNone {
		t.Fatalf("status after probe recovery = %+v", status)
	}
}

func awaitTimer(t *testing.T, clock *testClock, at time.Time) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		clock.mu.Lock()
		for _, timer := range clock.timers {
			if timer.Equal(at) {
				clock.mu.Unlock()
				return
			}
		}
		clock.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for fake timer at %v", at)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRuntimeCanStartAfterMissingSourceAndOff(t *testing.T) {
	session := newTestSession()
	runtime := NewRuntime("alpha", testTransport(func(context.Context, profile.ID, profile.Effective) (Session, error) {
		return session, nil
	}), RuntimeOptions{})
	t.Cleanup(runtime.Off)

	runtime.Missing()
	status := runtime.Status()
	if !status.DesiredOn || status.State != StateFailed || status.LastError != FailureSourceMissing {
		t.Fatalf("missing source status = %+v", status)
	}
	runtime.Off()
	status = runtime.Status()
	if status.DesiredOn || status.State != StateOff {
		t.Fatalf("off status after missing source = %+v", status)
	}
	runtime.Start(testSettings())
	awaitStatus(t, runtime, StateRunning)
}

func TestRuntimeSnapshotOwnsPortsAndReleasesThemOnExit(t *testing.T) {
	clock := newTestClock()
	allocated := map[int]uint16{2: 32769}
	session := &testAllocatedSession{testSession: newTestSession(), ports: allocated}
	runtime := NewRuntime("alpha", testTransport(func(context.Context, profile.ID, profile.Effective) (Session, error) {
		return session, nil
	}), RuntimeOptions{Clock: clock})
	t.Cleanup(runtime.Off)
	runtime.Start(testSettings())
	awaitStatus(t, runtime, StateRunning)

	status, ports := runtime.Snapshot()
	if status.State != StateRunning || len(ports) != 1 || ports[2] != 32769 {
		t.Fatalf("running snapshot = %+v, ports %v", status, ports)
	}
	allocated[2] = 40000
	ports[2] = 40001
	if _, next := runtime.Snapshot(); next[2] != 32769 {
		t.Fatalf("snapshot exposed mutable port data: %v", next)
	}
	session.done <- errors.New("session stopped")
	awaitStatus(t, runtime, StateBackoff)
	if status, ports := runtime.Snapshot(); ports != nil {
		t.Fatalf("snapshot in %s retained stale ports: %v", status.State, ports)
	}
}

type testAllocatedSession struct {
	*testSession
	ports map[int]uint16
}

func (s *testAllocatedSession) AllocatedPorts() map[int]uint16 { return s.ports }
