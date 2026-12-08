package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

const previewTimeout = 2 * time.Minute

type Client struct {
	Path string
}

func (c Client) List(ctx context.Context) ([]View, error) {
	var views []View
	err := c.call(ctx, http.MethodGet, "/v1/profiles", nil, &views)
	return views, err
}

func (c Client) ExportProfiles(ctx context.Context, selectors []string) (profile.Bundle, error) {
	var bundle profile.Bundle
	err := c.call(ctx, http.MethodPost, "/v1/profile-export", selectors, &bundle)
	return bundle, err
}

func (c Client) ImportProfiles(ctx context.Context, bundle profile.Bundle) error {
	return c.call(ctx, http.MethodPost, "/v1/profile-import", bundle, nil)
}

func (c Client) Status(ctx context.Context, id profile.ID) (View, error) {
	var view View
	err := c.call(ctx, http.MethodGet, profilePath(id), nil, &view)
	return view, err
}

func (c Client) Resolve(ctx context.Context, selector string) (View, error) {
	var view View
	query := url.Values{"profile": {selector}}
	err := c.call(ctx, http.MethodGet, "/v1/profile-selector?"+query.Encode(), nil, &view)
	return view, err
}

func (c Client) Register(ctx context.Context, name string, conn profile.Connection, overrides profile.Overrides) (View, error) {
	return c.RegisterDestination(ctx, name, conn, overrides, nil)
}

func (c Client) RegisterDestination(ctx context.Context, name string, conn profile.Connection, overrides profile.Overrides, destination *profile.CommandDestination) (View, error) {
	var view View
	err := c.call(ctx, http.MethodPost, "/v1/profiles", registration{
		Name: name, Connection: conn, Overrides: overrides, Destination: destination,
	}, &view)
	return view, err
}

func (c Client) Edit(ctx context.Context, id profile.ID, name string, overrides profile.Overrides) error {
	return c.EditReviewed(ctx, View{ID: id}, name, overrides)
}

func (c Client) EditReviewed(ctx context.Context, reviewed View, name string, overrides profile.Overrides) error {
	return c.call(ctx, http.MethodPut, profilePath(reviewed.ID), edit{
		Name: name, Overrides: overrides, Revision: reviewed.Revision,
	}, nil)
}

func (c Client) Delete(ctx context.Context, id profile.ID) error {
	return c.call(ctx, http.MethodDelete, profilePath(id), nil, nil)
}

func (c Client) SetDesired(ctx context.Context, id profile.ID, on bool) error {
	action := "/off"
	if on {
		action = "/on"
	}
	return c.call(ctx, http.MethodPost, profilePath(id)+action, nil, nil)
}

func (c Client) Reconnect(ctx context.Context, id profile.ID) error {
	return c.call(ctx, http.MethodPost, profilePath(id)+"/reconnect", nil, nil)
}

func (c Client) History(ctx context.Context, id profile.ID) ([]supervisor.Event, error) {
	events := []supervisor.Event{}
	err := c.call(ctx, http.MethodGet, profilePath(id)+"/history", nil, &events)
	return events, err
}

func (c Client) Preview(ctx context.Context, path string, opts profile.ImportOptions) (Preview, error) {
	ctx, cancel := context.WithTimeout(ctx, previewTimeout+5*time.Second)
	defer cancel()
	var preview Preview
	err := c.decode(ctx, http.MethodPost, "/v1/preview", previewRequest{path, opts.Aliases, opts.Refresh, opts.AllowMatchExec}, &preview)
	return preview, err
}

func (c Client) Apply(ctx context.Context, token string) error {
	return c.call(ctx, http.MethodPost, "/v1/apply", applyRequest{token}, nil)
}

// Watch consumes bounded snapshots. Returning an error from onUpdate closes
// the subscription and returns that error to its caller.
func (c Client) Watch(ctx context.Context, onUpdate func([]View) error) error {
	res, err := c.request(ctx, http.MethodGet, "/v1/watch", nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	decoder := json.NewDecoder(res.Body)
	for {
		var views []View
		if err := decoder.Decode(&views); err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("daemon closed the status stream")
			}
			return err
		}
		if views == nil { // Heartbeat.
			continue
		}
		if err := onUpdate(views); err != nil {
			return err
		}
	}
}

func profilePath(id profile.ID) string {
	return "/v1/profiles/" + url.PathEscape(string(id))
}

func (c Client) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return c.decode(ctx, method, path, in, out)
}

func (c Client) decode(ctx context.Context, method, path string, in, out any) error {
	res, err := c.request(ctx, method, path, in)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return fmt.Errorf("decode daemon response: %w", err)
	}
	return nil
}

func (c Client) request(ctx context.Context, method, path string, in any) (*http.Response, error) {
	socketPath := c.Path
	if socketPath == "" {
		var err error
		socketPath, err = DefaultPath()
		if err != nil {
			return nil, err
		}
	}
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	dialer := net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: previewTimeout + 2*time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, "unix", socketPath)
			if err != nil {
				return nil, fmt.Errorf("ssh-proxy daemon unavailable: %w", err)
			}
			if err := checkPeer(conn.(*net.UnixConn)); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		defer res.Body.Close()
		var reported apiError
		if err := json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&reported); err == nil && reported.Message != "" {
			return nil, errors.New(reported.Message)
		}
		return nil, fmt.Errorf("daemon returned %s", res.Status)
	}
	return res, nil
}
