package supervisor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

var errProbeResponse = errors.New("health probe returned an unsuccessful HTTP status")

var probeHTTPClient = &http.Client{
	Transport: &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func probeEndpoint(ctx context.Context, policy profile.ProbePolicy) error {
	endpoint := policy.Endpoint.String()
	if policy.Path == "" {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "tcp", endpoint)
		if err == nil {
			return conn.Close()
		}
		return err
	}
	target := url.URL{Scheme: "http", Host: endpoint, Path: policy.Path}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	response, err := probeHTTPClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errProbeResponse
	}
	return nil
}

func (r *Runtime) monitor(ctx context.Context, session Session, probe *profile.ProbePolicy) (time.Time, error) {
	r.publish(ctx, StateRunning, initialHealth(probe), FailureNone, time.Time{})
	if probe != nil {
		probeCtx, cancel := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			r.probeLoop(probeCtx, *probe)
		}()
		defer func() {
			cancel()
			<-stopped
		}()
	}
	select {
	case err := <-session.Done():
		return r.opts.Clock.Now(), err
	case <-ctx.Done():
		return r.opts.Clock.Now(), ctx.Err()
	}
}

func (r *Runtime) probeLoop(ctx context.Context, policy profile.ProbePolicy) {
	failures := 0
	for ctx.Err() == nil {
		if err := r.runProbe(ctx, policy); err == nil {
			failures = 0
			r.publish(ctx, StateRunning, HealthHealthy, FailureNone, time.Time{})
		} else if failures < policy.FailureThreshold {
			failures++
			if failures == policy.FailureThreshold {
				r.publish(ctx, StateRunning, HealthUnhealthy, FailureProbe, time.Time{})
			}
		}
		interval := r.opts.Clock.NewTimer(policy.Interval)
		select {
		case <-ctx.Done():
			interval.Stop()
			return
		case <-interval.C():
		}
	}
}

func (r *Runtime) runProbe(ctx context.Context, policy profile.ProbePolicy) error {
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := r.opts.Clock.NewTimer(policy.Timeout)
	defer timer.Stop()
	result := make(chan error, 1)
	go func() {
		result <- r.opts.Probe(probeCtx, policy)
	}()
	select {
	case err := <-result:
		return err
	case <-timer.C():
		cancel()
		<-result
		return context.DeadlineExceeded
	case <-ctx.Done():
		<-result
		return ctx.Err()
	}
}
