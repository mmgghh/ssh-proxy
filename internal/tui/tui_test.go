//go:build linux

package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

func TestDashboardPTY(t *testing.T) {
	api := &fixtureAPI{
		views: []control.View{
			{ID: "first", Name: "First fixture", Connection: profile.Connection{Host: "first.test"}},
			{ID: "second", Name: "Second fixture", Connection: profile.Connection{Host: "second.test"},
				Forwards: []profile.Forward{{Kind: profile.ForwardDynamic, Listen: profile.Endpoint{Port: 1080}}},
				Policy:   profile.DefaultPolicy(), Overrides: profile.Overrides{Connection: &profile.Connection{Host: "override.test"}}},
		},
		updated: make(chan struct{}, 1),
	}
	screen := openDashboard(t, api)
	screen.wait("First fixture")
	screen.typeKeys("\x1b[Bd")
	screen.wait("second.test")
	screen.typeKeys("er")
	screen.wait("Jumps")
	screen.typeKeys("\x15direct\rs")
	screen.wait("Saved profile")
	api.mu.Lock()
	overrides := api.views[1].Overrides
	api.mu.Unlock()
	if overrides.Route.Mode != profile.RouteDirect || overrides.Connection == nil || overrides.Connection.Host != "override.test" {
		t.Fatalf("edited overrides = %+v", overrides)
	}

	const identity = "/tmp/key files/alice's key"
	screen.typeKeys("ei")
	screen.wait("Destination identity")
	screen.typeKeys(identity + "\rs")
	screen.wait("\r\nIdentity file  " + identity)
	screen.wait("Saved profile")
	api.mu.Lock()
	savedIdentity := api.views[1].Overrides.IdentityFile
	api.mu.Unlock()
	if savedIdentity != identity {
		t.Fatalf("saved identity = %q, want %q", savedIdentity, identity)
	}
	screen.typeKeys("ei")
	screen.wait(identity)
	screen.typeKeys("\x15\rs")
	screen.wait("\r\nIdentity file  inherited")
	screen.wait("Saved profile")
	api.mu.Lock()
	savedIdentity = api.views[1].Overrides.IdentityFile
	api.mu.Unlock()
	if savedIdentity != "" {
		t.Fatalf("cleared identity = %q", savedIdentity)
	}

	screen.typeKeys("ef")
	screen.wait("Inherited forwards")
	screen.typeKeys("r")
	screen.wait("Replacement forwards")
	screen.wait("dynamic 1080")
	screen.typeKeys("a")
	screen.wait("Endpoints")
	screen.typeKeys("\t127.0.0.1:9090 service.test:80\r")
	screen.wait("local 127.0.0.1:9090 service.test:80")
	screen.typeKeys("\x1b")
	screen.wait("Forwards  2 replacement entries")
	screen.typeKeys("p")
	screen.wait("Keepalive interval")
	screen.typeKeys("\x15override\t\x1545s\r")
	screen.wait("Policy  override")
	screen.typeKeys("s")
	screen.wait("Saved profile")
	api.mu.Lock()
	replacement := api.views[1].Overrides.Forwards
	policy := api.views[1].Overrides.Policy
	api.mu.Unlock()
	if replacement == nil || len(replacement.Items) != 2 || replacement.Items[0].Listen.Port != 1080 ||
		replacement.Items[1].Listen.Port != 9090 || replacement.Items[1].Target.Host != "service.test" {
		t.Fatalf("seeded forwards = %+v", replacement)
	}

	if policy == nil || policy.Keepalive.Interval != 45*time.Second || !policy.Retry.Enabled {
		t.Fatalf("edited policy = %+v", policy)
	}

	screen.typeKeys("o")
	screen.wait("Observed running")
	screen.wait("Requested on for Second fixture")
	screen.typeKeys("x")
	screen.wait("Observed off")
	screen.wait("Requested off for Second fixture")
	screen.typeKeys("o")
	screen.wait("Observed running")
	screen.wait("Requested on for Second fixture")
	screen.typeKeys("r")
	screen.wait("fixture reconnect failure")
	screen.resize(48, 9)
	screen.wait("\r\nr Reconnect e Edit h History n Register i Import")
	screen.typeKeys("q")
	screen.finish()
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.views[0].Status.DesiredOn || !api.views[1].Status.DesiredOn {
		t.Fatalf("unexpected desired states after exit: %+v", api.views)
	}
}

func TestDashboardImportRequiresConsentAndApply(t *testing.T) {
	api := &fixtureAPI{updated: make(chan struct{}, 1)}
	screen := openDashboard(t, api)
	screen.wait("No profiles")
	screen.typeKeys("i")
	screen.wait("SSH config path")
	screen.typeKeys("/fixture/config\r")
	screen.wait("Match exec")
	screen.typeKeys("a")
	screen.typeKeys("y")
	screen.wait("example.test")
	api.mu.Lock()
	previews := append([]bool(nil), api.previews...)
	applied := api.applied
	api.mu.Unlock()
	if !reflect.DeepEqual(previews, []bool{false, true}) || applied != "" {
		t.Fatalf("before apply: previews %v, applied %q", previews, applied)
	}
	screen.typeKeys("a")
	screen.wait("Applied import")
	api.mu.Lock()
	applied = api.applied
	api.mu.Unlock()
	if applied != "fixture-token" {
		t.Fatalf("applied token = %q", applied)
	}
	screen.typeKeys("q")
	screen.finish()
}

func TestDashboardRespondsDuringSlowRequestAndRestoresOnCancellation(t *testing.T) {
	api := &fixtureAPI{
		views: []control.View{
			{ID: "first", Name: "First fixture", Connection: profile.Connection{Host: "first.test"}},
			{ID: "second", Name: "Second fixture", Connection: profile.Connection{Host: "second.test"}},
		},
		updated:           make(chan struct{}, 1),
		reconnectCanceled: make(chan struct{}),
	}
	screen := openDashboard(t, api)
	screen.wait("First fixture")
	screen.typeKeys("r")
	screen.wait("Requesting reconnect")
	screen.typeKeys("jd")
	screen.wait("second.test")
	screen.cancel()
	screen.finish()
	select {
	case <-api.reconnectCanceled:
	case <-time.After(4 * time.Second):
		t.Fatal("request did not observe dashboard cancellation")
	}
}

type fixtureAPI struct {
	mu                sync.Mutex
	views             []control.View
	updated           chan struct{}
	previews          []bool
	applied           string
	reconnectCanceled chan struct{}
}

func (f *fixtureAPI) Watch(ctx context.Context, publish func([]control.View) error) error {
	for {
		f.mu.Lock()
		views := append([]control.View(nil), f.views...)
		f.mu.Unlock()
		if err := publish(views); err != nil {
			return err
		}
		select {
		case <-f.updated:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (f *fixtureAPI) Register(context.Context, string, profile.Connection, profile.Overrides) (control.View, error) {
	return control.View{}, errors.New("unexpected registration")
}

func (f *fixtureAPI) EditReviewed(_ context.Context, reviewed control.View, name string, overrides profile.Overrides) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.views {
		if f.views[i].ID == reviewed.ID {
			f.views[i].Name, f.views[i].Overrides = name, overrides
			if overrides.Forwards != nil {
				f.views[i].Forwards = overrides.Forwards.Items
			}
			f.notify()
			return nil
		}
	}
	return errors.New("missing profile")
}

func (f *fixtureAPI) SetDesired(_ context.Context, id profile.ID, desired bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.views {
		if f.views[i].ID == id {
			f.views[i].Status.DesiredOn = desired
			f.views[i].Status.State = supervisor.StateOff
			if desired {
				f.views[i].Status.State = supervisor.StateRunning
			}
			f.notify()
			return nil
		}
	}
	return errors.New("missing profile")
}

func (f *fixtureAPI) Reconnect(ctx context.Context, _ profile.ID) error {
	if f.reconnectCanceled != nil {
		<-ctx.Done()
		close(f.reconnectCanceled)
		return ctx.Err()
	}
	return errors.New("fixture reconnect failure")
}

func (f *fixtureAPI) History(context.Context, profile.ID) ([]supervisor.Event, error) {
	return nil, nil
}

func (f *fixtureAPI) Preview(_ context.Context, path string, opts profile.ImportOptions) (control.Preview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previews = append(f.previews, opts.AllowMatchExec)
	p := control.Preview{ConfigPath: path, Discovery: sshconfig.Discovery{MayExecute: true}}
	if !opts.AllowMatchExec {
		p.NeedsApproval = true
		return p, nil
	}
	p.Token = "fixture-token"
	p.Changes = []profile.ImportChange{{Alias: "fixture", Kind: profile.ImportAdded,
		Baseline: &profile.Baseline{Connection: profile.Connection{Host: "example.test"}}}}
	return p, nil
}

func (f *fixtureAPI) Apply(_ context.Context, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = token
	return nil
}

func (f *fixtureAPI) notify() {
	select {
	case f.updated <- struct{}{}:
	default:
	}
}

type dashboardPTY struct {
	t       *testing.T
	master  *os.File
	slave   *os.File
	output  chan string
	pending string
	done    chan error
	cancel  context.CancelFunc
	before  syscall.Termios
}

func openDashboard(t *testing.T, api *fixtureAPI) *dashboardPTY {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENODEV) {
		t.Skip("devpts is unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	var unlock, number uint32
	ptyIOCTL(t, master, syscall.TIOCSPTLCK, unsafe.Pointer(&unlock))
	ptyIOCTL(t, master, syscall.TIOCGPTN, unsafe.Pointer(&number))
	slave, err := os.OpenFile("/dev/pts/"+strconv.FormatUint(uint64(number), 10), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	screen := &dashboardPTY{t: t, master: master, slave: slave, output: make(chan string, 16), done: make(chan error, 1)}
	ptyIOCTL(t, slave, syscall.TCGETS, unsafe.Pointer(&screen.before))
	screen.setSize(96, 28)
	ctx, cancel := context.WithCancel(context.Background())
	screen.cancel = cancel
	t.Cleanup(cancel)
	readerCtx, stopReader := context.WithCancel(context.Background())
	t.Cleanup(stopReader)
	go func() {
		defer close(screen.output)
		var buf [4096]byte
		for {
			n, err := master.Read(buf[:])
			if n > 0 {
				select {
				case screen.output <- string(buf[:n]):
				case <-readerCtx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { screen.done <- run(ctx, api, slave, slave) }()
	return screen
}

func (p *dashboardPTY) typeKeys(keys string) {
	p.t.Helper()
	if _, err := io.WriteString(p.master, keys); err != nil {
		p.t.Fatal(err)
	}
}

func (p *dashboardPTY) wait(fragment string) {
	p.t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for {
		if pos := strings.Index(p.pending, fragment); pos >= 0 {
			p.pending = p.pending[pos+len(fragment):]
			return
		}
		select {
		case output, ok := <-p.output:
			if !ok {
				p.t.Fatalf("terminal closed before %q in %q", fragment, p.pending)
			}
			p.pending += output
		case <-timer.C:
			p.t.Fatalf("missing %q from terminal output %q", fragment, p.pending)
		}
	}
}

func (p *dashboardPTY) setSize(cols, rows uint16) {
	p.t.Helper()
	size := [4]uint16{rows, cols, 0, 0}
	ptyIOCTL(p.t, p.slave, syscall.TIOCSWINSZ, unsafe.Pointer(&size))
}

func (p *dashboardPTY) resize(cols, rows uint16) {
	p.t.Helper()
	p.setSize(cols, rows)
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGWINCH); err != nil {
		p.t.Fatal(err)
	}
}

func (p *dashboardPTY) finish() {
	p.t.Helper()
	select {
	case err := <-p.done:
		if err != nil {
			p.t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		p.t.Fatal("dashboard did not exit")
	}
	var after syscall.Termios
	ptyIOCTL(p.t, p.slave, syscall.TCGETS, unsafe.Pointer(&after))
	if p.before != after {
		p.t.Fatal("terminal mode changed after dashboard exit")
	}
	p.wait("\x1b[?1049l")
}

func ptyIOCTL(t *testing.T, file *os.File, cmd uintptr, value unsafe.Pointer) {
	t.Helper()
	if _, _, err := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), cmd, uintptr(value)); err != 0 {
		t.Fatal(err)
	}
}
