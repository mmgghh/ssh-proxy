package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

func TestProfileFileRoundTrip(t *testing.T) {
	dir := cliStore(t)
	source, sourceStore := registrationClient(t, dir)
	runCLI(t, source, 0, "register", "--name", "Work web", "--", "ssh",
		"-i", filepath.Join(dir, "work key"), "-L", "8080:localhost:80", "workhost")
	runCLI(t, source, 0, "register", "--name", "SOCKS", "--host", "relay", "-D", "1080")
	runCLI(t, source, 0, "register", "--name", "Other", "--host", "testhost")
	state, err := sourceStore.Load()
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "profiles.json")
	runCLI(t, source, 0, "export", "--output", path, "Work web", string(state.Profiles[1].ID))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("export permissions = %o, want 600", info.Mode().Perm())
	}
	runCLI(t, source, 1, "export", "--output", path, "Other")

	target, targetStore := registrationClient(t, cliStore(t))
	runCLI(t, target, 0, "import", "--file", path)
	got, err := targetStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Profiles, state.Profiles[:2]) {
		t.Fatalf("imported profiles = %#v, want %#v", got.Profiles, state.Profiles[:2])
	}
}

func TestProfileFileConflictIsAtomic(t *testing.T) {
	dir := cliStore(t)
	source, _ := registrationClient(t, dir)
	runCLI(t, source, 0, "register", "--name", "New", "--host", "newhost")
	runCLI(t, source, 0, "register", "--name", "Existing", "--host", "sourcehost")
	path := filepath.Join(dir, "all.json")
	runCLI(t, source, 0, "export", "--output", path)

	target, store := registrationClient(t, cliStore(t))
	runCLI(t, target, 0, "register", "--name", "Existing", "--host", "targethost")
	if result := runCLI(t, target, 1, "import", "--file", path); !strings.Contains(result, profile.ErrNameConflict.Error()) {
		t.Fatalf("unexpected error: %s", result)
	}
	state, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Profiles) != 1 || state.Profiles[0].Manual.Host != "targethost" {
		t.Fatalf("conflicting import changed profiles: %#v", state.Profiles)
	}
}

func TestProfileFilePreservesOpenSSHSourceAndImportsOff(t *testing.T) {
	dir := cliStore(t)
	want := profile.Profile{
		ID:   "work-id",
		Name: "Work tunnel",
		Source: &profile.Source{
			Alias: "work-alias", ConfigPath: filepath.Join(dir, "ssh-config"),
			Baseline: profile.Baseline{
				Connection: profile.Connection{Host: "workhost", User: "deployer", Port: 2222},
				Options:    map[string][]string{"proxyjump": {"bastion"}},
			},
		},
	}
	store := profile.Store{Path: filepath.Join(dir, "state.json")}
	if err := store.Save(profile.State{Version: profile.CurrentVersion, Profiles: []profile.Profile{want}}); err != nil {
		t.Fatal(err)
	}
	source, _ := registrationClient(t, dir)
	data := runCLI(t, source, 0, "export", "work-alias")
	edited := strings.Replace(data, `"desired_on": false`, `"desired_on": true`, 1)
	if edited == data {
		t.Fatal("example file did not contain desired_on")
	}
	path := filepath.Join(dir, "work.json")
	target, targetStore := registrationClient(t, cliStore(t))
	if err := os.WriteFile(path, []byte(edited+"{}"), 0600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, target, 1, "import", "--file", path)
	if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, target, 0, "import", "--file", path)
	runCLI(t, target, 1, "import", "--file", path)
	got, err := targetStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Profiles, []profile.Profile{want}) {
		t.Fatalf("imported profiles = %#v, want %#v", got.Profiles, want)
	}
}
