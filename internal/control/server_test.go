package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

type unusedTransport struct{}

func (unusedTransport) Start(context.Context, profile.ID, profile.Effective) (supervisor.Session, error) {
	return nil, supervisor.ErrForward
}

func TestSocketOwnershipAndOperations(t *testing.T) {
	dir, err := os.MkdirTemp("", "ssh-control-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")
	socket, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != os.ModeSocket|0600 {
		t.Fatalf("socket permissions: %v (%v)", info, err)
	}
	if second, err := Acquire(path); !errors.Is(err, ErrDaemonRunning) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("second instance: %v", err)
	}

	manager, err := supervisor.OpenManager(profile.Store{Path: filepath.Join(dir, "state.json")}, unusedTransport{}, supervisor.RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	server := Server{Manager: manager}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, socket) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	}()

	client := Client{Path: path}
	registered, err := client.Register(ctx, "fixture", profile.Connection{Host: "127.0.0.1"}, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Edit(ctx, registered.ID, "edited", profile.Overrides{}); err != nil {
		t.Fatal(err)
	}
	if err := client.EditReviewed(ctx, registered, "out of date", profile.Overrides{}); err == nil ||
		!strings.Contains(err.Error(), "profile changed") {
		t.Fatalf("stale edit was not rejected: %v", err)
	}
	config := filepath.Join(dir, "config")
	effect := filepath.Join(dir, "approved")
	contents := "Match exec \"touch " + effect + "\"\n\nHost fixture-alias\n  HostName 127.0.0.1\n  ProxyCommand fixture-secret\n"
	if err := os.WriteFile(config, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	passive, err := client.Preview(ctx, config, profile.ImportOptions{})
	if err != nil || !passive.NeedsApproval || passive.Token != "" || len(passive.Discovery.Aliases) != 1 {
		t.Fatalf("passive discovery: %+v (%v)", passive, err)
	}
	if _, err := os.Stat(effect); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("passive discovery executed Match: %v", err)
	}
	resolved, err := client.Preview(ctx, config, profile.ImportOptions{AllowMatchExec: true})
	if err != nil || resolved.Token == "" || len(resolved.Changes) != 1 {
		t.Fatalf("resolved import: %+v (%v)", resolved, err)
	}
	if _, err := os.Stat(effect); err != nil {
		t.Fatalf("effective resolution skipped fixture Match: %v", err)
	}
	if resolved.Changes[0].Baseline.Options != nil {
		t.Fatal("native options were sent with preview")
	}
	if err := client.Apply(ctx, resolved.Token); err != nil {
		t.Fatal(err)
	}
	if err := client.Apply(ctx, resolved.Token); err == nil || !strings.Contains(err.Error(), "preview token") {
		t.Fatalf("token reuse: %v", err)
	}
	edited := strings.Replace(contents, "fixture-secret", "fixture-new-secret", 1)
	if err := os.WriteFile(config, []byte(edited), 0600); err != nil {
		t.Fatal(err)
	}
	refresh, err := client.Preview(ctx, config, profile.ImportOptions{AllowMatchExec: true, Refresh: true})
	if names := refresh.ChangedOptions["fixture-alias"]; err != nil || len(names) != 1 || names[0] != "proxycommand" ||
		len(refresh.Changes) != 1 || refresh.Changes[0].Baseline.Options != nil || refresh.Changes[0].Previous.Options != nil {
		t.Fatalf("refresh of native option: %+v (%v)", refresh, err)
	}
	if err := client.SetDesired(ctx, registered.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := client.Watch(ctx, func(views []View) error {
		if len(views) != 2 || views[0].Name != "edited" || !views[0].Status.DesiredOn || views[1].Status.DesiredOn {
			t.Fatalf("wrong watch snapshot: %+v", views)
		}
		if views[0].Status.LastError == supervisor.FailureForward {
			return errWatchDone
		}
		return nil
	}); !errors.Is(err, errWatchDone) {
		t.Fatalf("watch: %v", err)
	}

	imported, err := client.Resolve(ctx, "fixture-alias")
	if err != nil || imported.Alias != "fixture-alias" {
		t.Fatalf("resolve imported alias: %+v (%v)", imported, err)
	}
	if err := client.EditReviewed(ctx, imported, "name / with spaces", imported.Overrides); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{"fixture-alias", "name / with spaces", string(imported.ID)} {
		view, err := client.Resolve(ctx, selector)
		if err != nil || view.ID != imported.ID {
			t.Fatalf("resolve %q: %+v (%v)", selector, view, err)
		}
	}
	if err := client.Watch(ctx, func(views []View) error {
		switch len(views) {
		case 2:
			return client.Delete(ctx, imported.ID)
		case 1:
			if views[0].ID != registered.ID {
				t.Fatalf("watch retained deleted profile: %+v", views)
			}
			return errWatchDone
		default:
			t.Fatalf("unexpected watch snapshot: %+v", views)
			return nil
		}
	}); !errors.Is(err, errWatchDone) {
		t.Fatalf("watch after delete: %v", err)
	}
	if _, err := client.Resolve(ctx, "fixture-alias"); err == nil || !strings.Contains(err.Error(), "profile not found") {
		t.Fatalf("resolve deleted alias: %v", err)
	}
	if found, err := os.ReadFile(config); err != nil || string(found) != edited {
		t.Fatalf("deleting managed profile changed the source config: %q (%v)", found, err)
	}

	// This name becomes occupied after review. Apply must recheck the entire
	// batch under the writer lock, including additions after the collision.
	batchConfig := filepath.Join(dir, "batch")
	if err := os.WriteFile(batchConfig, []byte("Host simultaneous another\n  HostName 127.0.0.1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	batch, err := client.Preview(ctx, batchConfig, profile.ImportOptions{AllowMatchExec: true})
	if err != nil || batch.Token == "" {
		t.Fatalf("batch preview: %+v (%v)", batch, err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for i := 0; i < cap(results); i++ {
		go func() {
			<-start
			_, err := client.Register(ctx, "simultaneous", profile.Connection{Host: "127.0.0.1"}, profile.Overrides{})
			results <- err
		}()
	}
	close(start)
	var successful int
	for i := 0; i < cap(results); i++ {
		if err := <-results; err == nil {
			successful++
		} else if !strings.Contains(err.Error(), "display name already in use") {
			t.Fatalf("concurrent register: %v", err)
		}
	}
	if successful != 1 {
		t.Fatalf("concurrent register succeeded %d times, want one", successful)
	}
	if err := client.Apply(ctx, batch.Token); err == nil || !strings.Contains(err.Error(), "display name already in use") {
		t.Fatalf("stale display name apply: %v", err)
	}
	if _, err := client.Resolve(ctx, "another"); err == nil || !strings.Contains(err.Error(), "profile not found") {
		t.Fatalf("resolve addition from rejected batch: %v", err)
	}
}

var errWatchDone = errors.New("test received the expected status")
