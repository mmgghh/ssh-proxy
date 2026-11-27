package profile

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestImportRefreshPreservesOverridesAndSourceFiles(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	ctx := context.Background()
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	defaults := filepath.Join(dir, "defaults")
	root := []byte("Include " + defaults + "\n")
	initial := []byte("Host amber blue\n HostName old.fixture.invalid\n LocalForward 12345 old.fixture.invalid:80\n")
	writeConfig(t, config, root)
	writeConfig(t, defaults, initial)

	importer := Importer{}
	state, manual, err := RegisterManual(State{Version: CurrentVersion}, "manual", Connection{Host: "manual.fixture.invalid"}, Overrides{})
	if err != nil || manual.ID == "" || manual.DesiredOn {
		t.Fatalf("manual registration = %#v, %v", manual, err)
	}
	first, err := importer.Preview(ctx, state, config, ImportOptions{AllowMatchExec: true})
	if err != nil || len(first.Changes) != 2 {
		t.Fatalf("first preview = %#v, %v", first, err)
	}
	state, err = first.Apply(state)
	if err != nil || len(state.Profiles) != 3 || state.Profiles[1].DesiredOn || state.Profiles[2].DesiredOn {
		t.Fatalf("import = %#v, %v", state, err)
	}
	if _, err := first.Apply(state); !errors.Is(err, ErrImportStale) {
		t.Fatalf("a stale import should not create duplicates, got %v", err)
	}
	for _, p := range state.Profiles[1:] {
		if p.Source.Baseline.Connection.Host != "old.fixture.invalid" || len(p.Effective().Forwards) != 1 {
			t.Fatalf("baseline for %s = %#v", p.Name, p.Source.Baseline)
		}
	}
	amber := state.Profiles[1].WithReplacementForwards()
	amber.Overrides.Forwards.Items = nil
	amber.DesiredOn = true
	state.Profiles[1] = amber

	edited := []byte("Host amber amber\n HostName new.fixture.invalid\n LocalForward 12346 new.fixture.invalid:81\n")
	writeConfig(t, defaults, edited)
	refresh, err := importer.Preview(ctx, state, config, ImportOptions{Refresh: true, AllowMatchExec: true})
	if err != nil || len(refresh.Changes) != 2 ||
		refresh.Changes[0].Kind != ImportUpdated || refresh.Changes[1].Kind != ImportMissing ||
		!reflect.DeepEqual(refresh.Changes[0].Conflicts, []string{"forwards"}) {
		t.Fatalf("refresh preview = %#v, %v", refresh, err)
	}
	refreshed, err := refresh.Apply(state)
	if err != nil || len(refreshed.Profiles) != 3 {
		t.Fatalf("apply refresh = %#v, %v", refreshed, err)
	}
	gotAmber, gotBlue := refreshed.Profiles[1], refreshed.Profiles[2]
	if gotAmber.ID != amber.ID || !gotAmber.DesiredOn || len(gotAmber.Effective().Forwards) != 0 ||
		gotAmber.Source.Baseline.Connection.Host != "new.fixture.invalid" || !gotBlue.Source.Missing {
		t.Fatalf("updated profiles = %#v, %#v", gotAmber, gotBlue)
	}
	if state.Profiles[1].Source.Baseline.Connection.Host != "old.fixture.invalid" || state.Profiles[2].Source.Missing {
		t.Fatal("applying the refresh mutated the original state")
	}
	second, err := importer.Preview(ctx, refreshed, config, ImportOptions{Refresh: true, AllowMatchExec: true})
	if err != nil || len(second.Changes) != 0 {
		t.Fatalf("repeated refresh = %#v, %v", second, err)
	}
	again, err := second.Apply(refreshed)
	if err != nil || !reflect.DeepEqual(again, refreshed) {
		t.Fatalf("repeated apply = %#v, %v", again, err)
	}
	for path, want := range map[string][]byte{config: root, defaults: edited} {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("source %s changed to %q, %v", path, got, err)
		}
	}
}

func TestFailedRefreshKeepsAcceptedBaseline(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	path := filepath.Join(t.TempDir(), "config")
	writeConfig(t, path, []byte("Host amber\n HostName fixture.invalid\n"))
	ctx := context.Background()
	importer := Importer{}
	initial := State{Version: CurrentVersion}
	first, err := importer.Preview(ctx, initial, path, ImportOptions{AllowMatchExec: true})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := first.Apply(initial)
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, []byte("Host amber\n InvalidFixtureDirective true\n"))
	broken, err := importer.Preview(ctx, accepted, path, ImportOptions{Refresh: true, AllowMatchExec: true})
	if err != nil || len(broken.Changes) != 1 || broken.Changes[0].Kind != ImportUnresolved {
		t.Fatalf("failed preview = %#v, %v", broken, err)
	}
	kept, err := broken.Apply(accepted)
	if !errors.Is(err, ErrImportUnresolved) || !reflect.DeepEqual(kept, accepted) {
		t.Fatalf("failed apply = %#v, %v", kept, err)
	}
	writeConfig(t, path, []byte("InvalidFixtureDirective true\n"))
	broken, err = importer.Preview(ctx, accepted, path, ImportOptions{Refresh: true, AllowMatchExec: true})
	if err != nil || len(broken.Changes) != 1 || broken.Changes[0].Kind != ImportUnresolved {
		t.Fatalf("undiscoverable preview = %#v, %v", broken, err)
	}
}

func TestPreviewRequiresApprovalBeforeMatchExec(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	marker := filepath.Join(dir, "ran")
	ctx := context.Background()
	importer := Importer{}
	initial := State{Version: CurrentVersion}
	writeConfig(t, config, []byte("Host amber\n HostName fixture.invalid\n"))
	passive, err := importer.Preview(ctx, initial, config, ImportOptions{})
	if err != nil || len(passive.Discovery.Aliases) != 1 || len(passive.Changes) != 0 ||
		!passive.NeedsApproval || passive.ResolutionNotice == "" {
		t.Fatalf("initial discovery should always warn before effective resolution, got %#v, %v", passive, err)
	}
	writeConfig(t, config, []byte("Host amber\n HostName fixture.invalid\nMatch exec \"touch "+marker+"\"\n"))
	waiting, err := importer.Preview(ctx, initial, config, ImportOptions{})
	if err != nil || !waiting.Discovery.MayExecute {
		t.Fatalf("passive preview = %#v, %v", waiting, err)
	}
	if _, err := waiting.Apply(initial); !errors.Is(err, ErrMatchExecApproval) {
		t.Fatalf("unapproved apply = %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Match exec ran without approval, stat = %v", err)
	}
	approved, err := importer.Preview(ctx, initial, config, ImportOptions{AllowMatchExec: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := approved.Apply(initial); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("approved resolution did not run Match exec, stat = %v", err)
	}
}

func TestUnsupportedForwardIsReportedBeforeApplying(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	path := filepath.Join(t.TempDir(), "config")
	writeConfig(t, path, []byte("Host amber\n HostName fixture.invalid\n LocalForward /tmp/fixture.sock /tmp/destination.sock\n"))
	initial := State{Version: CurrentVersion}
	preview, err := (Importer{}).Preview(context.Background(), initial, path, ImportOptions{AllowMatchExec: true})
	if err != nil || len(preview.Changes) != 1 || preview.Changes[0].Kind != ImportUnresolved ||
		preview.Changes[0].Error == "" {
		t.Fatalf("unsupported preview = %#v, %v", preview, err)
	}
	if _, err := preview.Apply(initial); !errors.Is(err, ErrImportUnresolved) {
		t.Fatalf("apply unsupported forward = %v", err)
	}
}

func TestImportOnlyUsesActiveLiteralDeclarations(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	root := t.TempDir()
	config := filepath.Join(root, "config")
	included := filepath.Join(root, "conditional")
	writeConfig(t, config, []byte("Host denied !denied\n HostName ignored.fixture.invalid\n\nMatch originalhost permitted\n Include "+included+"\n"))
	writeConfig(t, included, []byte("Host inactive permitted\n HostName accepted.fixture.invalid\n"))
	initial := State{Version: CurrentVersion}
	preview, err := (Importer{}).Preview(context.Background(), initial, config, ImportOptions{AllowMatchExec: true})
	if err != nil || len(preview.Changes) != 3 {
		t.Fatalf("conditional preview = %#v, %v", preview, err)
	}
	got, err := preview.Apply(initial)
	if err != nil || len(got.Profiles) != 1 || got.Profiles[0].Source.Alias != "permitted" ||
		got.Profiles[0].Source.Baseline.Connection.Host != "accepted.fixture.invalid" {
		t.Fatalf("apply active aliases = %#v, %v", got, err)
	}
}

func TestRefreshUpdatesIndependentProfilesSharingAnAlias(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH client unavailable")
	}
	path := filepath.Join(t.TempDir(), "config")
	writeConfig(t, path, []byte("Host amber\n HostName initial.fixture.invalid\n"))
	ctx := context.Background()
	importer := Importer{}
	initial := State{Version: CurrentVersion}
	first, err := importer.Preview(ctx, initial, path, ImportOptions{AllowMatchExec: true})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := first.Apply(initial)
	if err != nil {
		t.Fatal(err)
	}
	other := accepted.Profiles[0]
	other.ID = "second"
	other.Name = "second"
	other.DesiredOn = true
	other.Overrides.Route.Mode = RouteDirect
	accepted.Profiles = append(accepted.Profiles, other)
	writeConfig(t, path, []byte("Host amber\n HostName edited.fixture.invalid\n"))
	preview, err := importer.Preview(ctx, accepted, path, ImportOptions{Refresh: true, AllowMatchExec: true})
	if err != nil || len(preview.Changes) != 2 {
		t.Fatalf("shared alias preview = %#v, %v", preview, err)
	}
	updated, err := preview.Apply(accepted)
	if err != nil || len(updated.Profiles) != 2 || !updated.Profiles[1].DesiredOn ||
		updated.Profiles[1].Overrides.Route.Mode != RouteDirect {
		t.Fatalf("shared alias refresh = %#v, %v", updated, err)
	}
	for _, p := range updated.Profiles {
		if p.Source.Baseline.Connection.Host != "edited.fixture.invalid" {
			t.Fatalf("profile %q kept old host: %s", p.ID, p.Source.Baseline.Connection.Host)
		}
	}
}

func writeConfig(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestImportDisplayNameConflictsBlockWholeBatch(t *testing.T) {
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first")
	secondPath := filepath.Join(dir, "second")
	writeConfig(t, firstPath, []byte("Host shared\n HostName 127.0.0.1\n"))
	writeConfig(t, secondPath, []byte("Host shared other\n HostName 127.0.0.1\n"))
	ctx := context.Background()
	empty := State{Version: CurrentVersion}
	importer := Importer{}
	opts := ImportOptions{AllowMatchExec: true}
	first, err := importer.Preview(ctx, empty, firstPath, opts)
	if err != nil {
		t.Fatal(err)
	}
	state, err := first.Apply(empty)
	if err != nil {
		t.Fatal(err)
	}
	beforeConflict, err := importer.Preview(ctx, empty, secondPath, opts)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := beforeConflict.Apply(state); err == nil || len(next.Profiles) != 1 {
		t.Fatalf("approved preview overwrote a conflicting name: %+v (%v)", next, err)
	}

	for _, refresh := range []bool{false, true} {
		opts.Refresh = refresh
		review, err := importer.Preview(ctx, state, secondPath, opts)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, change := range review.Changes {
			if change.Alias == "shared" && strings.Contains(change.Error, string(state.Profiles[0].ID)) {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing display name diagnostic: %+v", review.Changes)
		}
		if next, err := review.Apply(state); err == nil || len(next.Profiles) != 1 {
			t.Fatalf("conflicting batch applied: %+v (%v)", next, err)
		}
	}
}

func TestImportBatchRejectsTwoAdditionsOfSameName(t *testing.T) {
	state := State{Version: CurrentVersion}
	source := Source{Alias: "duplicate", ConfigPath: "/home/test/config", Baseline: Baseline{Connection: Connection{Host: "host.example"}}}
	review := ImportPreview{ready: true, ConfigPath: source.ConfigPath, updates: []importUpdate{
		{id: "0123456789abcdef0123456789abcdef", after: source},
		{id: "0123456789abcdef0123456789abcdee", after: source},
	}}
	if next, err := review.Apply(state); err == nil || !strings.Contains(err.Error(), "duplicate") || len(next.Profiles) != 0 {
		t.Fatalf("batch with duplicate names applied: %+v (%v)", next, err)
	}
}
