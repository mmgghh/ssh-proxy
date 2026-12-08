package supervisor

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func TestImportRejectsIDUntilDeletionCompletes(t *testing.T) {
	stopping := make(chan struct{})
	cleanup, release := context.WithCancel(context.Background())
	defer release()
	transport := testTransport(func(context.Context, profile.ID, profile.Effective) (Session, error) {
		return &recordingSession{done: make(chan error), close: func() {
			close(stopping)
			<-cleanup.Done()
		}}, nil
	})
	m := openTestManager(t, profile.Store{Path: filepath.Join(t.TempDir(), "state.json")}, transport)
	p, err := m.Register("example", profile.Connection{Host: "host.example"}, profile.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDesired(p.ID, true); err != nil {
		t.Fatal(err)
	}
	managerState(t, m, p.ID, StateRunning)
	bundle := profile.Bundle{Version: profile.BundleVersion, Profiles: []profile.Profile{p}}
	deleted := make(chan error, 1)
	go func() { deleted <- m.Delete(p.ID) }()
	select {
	case <-stopping:
	case <-time.After(2 * time.Second):
		t.Fatal("delete did not begin cleaning up")
	}
	importErr := m.ImportProfiles(bundle)
	release()
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if importErr == nil {
		t.Fatal("import reused an ID before it was released")
	}
	if err := m.ImportProfiles(bundle); err != nil {
		t.Fatalf("import after cleanup: %v", err)
	}
}
