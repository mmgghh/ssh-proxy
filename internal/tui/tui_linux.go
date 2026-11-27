//go:build linux

// Package tui provides an interactive client of the supervisor's local API.
package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

type dashboardAPI interface {
	Watch(context.Context, func([]control.View) error) error
	Register(context.Context, string, profile.Connection, profile.Overrides) (control.View, error)
	EditReviewed(context.Context, control.View, string, profile.Overrides) error
	SetDesired(context.Context, profile.ID, bool) error
	Reconnect(context.Context, profile.ID) error
	History(context.Context, profile.ID) ([]supervisor.Event, error)
	Preview(context.Context, string, profile.ImportOptions) (control.Preview, error)
	Apply(context.Context, string) error
}

// Run keeps the dashboard attached to the terminal until quit or cancellation.
func Run(ctx context.Context, client control.Client, input, output *os.File) error {
	return run(ctx, client, input, output)
}

func run(parent context.Context, client dashboardAPI, input, output *os.File) (runErr error) {
	resizes := make(chan os.Signal, 1)
	signal.Notify(resizes, syscall.SIGWINCH)
	defer signal.Stop(resizes)

	restore, err := enterRaw(input, output)
	if err != nil {
		return err
	}
	defer func() {
		if err := restore(); runErr == nil && err != nil {
			runErr = fmt.Errorf("restore terminal mode: %w", err)
		}
	}()
	defer func() {
		if _, err := io.WriteString(output, "\x1b[?2004l\x1b[0m\x1b[?25h\x1b[?1049l"); runErr == nil && err != nil {
			runErr = err
		}
	}()
	if _, err := io.WriteString(output, "\x1b[?1049h\x1b[?25l\x1b[?2004h"); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(parent)
	keys := make(chan rune, 64)
	readerDone := make(chan error, 1)
	go func() { readerDone <- readKeys(ctx, input, keys) }()
	defer func() {
		cancel()
		if readerDone != nil {
			<-readerDone
		}
	}()

	updates := make(chan watchUpdate, 1)
	go watchProfiles(ctx, client, updates)

	a := dashboard{ctx: ctx, client: client, results: make(chan func(), 1), watchMessage: "Connecting to supervisor"}
	a.cols, a.rows = terminalSize(output)
	for {
		if err := a.draw(output); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-resizes:
			a.cols, a.rows = terminalSize(output)
		case err := <-readerDone:
			readerDone = nil
			if err == nil {
				return nil
			}
			return fmt.Errorf("read dashboard terminal: %w", err)
		case update := <-updates:
			if update.err != nil {
				a.watchMessage = "Supervisor unavailable: " + update.err.Error()
			} else {
				a.watchMessage = ""
			}
			if update.hasViews {
				a.setViews(update.views)
			}
		case complete := <-a.results:
			a.busy = ""
			complete()
		case key := <-keys:
			if a.handleKey(key) {
				return nil
			}
			// A pasted form value or key repeat can arrive in a burst.
			// Process a bounded batch so rendering and API updates keep moving.
			for i := 0; i < 31 && len(keys) > 0; i++ {
				if a.handleKey(<-keys) {
					return nil
				}
			}
		}
	}
}

type watchUpdate struct {
	views    []control.View
	hasViews bool
	err      error
}

func watchProfiles(ctx context.Context, client dashboardAPI, updates chan watchUpdate) {
	publish := func(update watchUpdate) {
		// The newest complete snapshot supersedes any pending snapshot.
		select {
		case previous := <-updates:
			if !update.hasViews {
				update.views, update.hasViews = previous.views, previous.hasViews
			}
		default:
		}
		select {
		case updates <- update:
		case <-ctx.Done():
		}
	}
	for ctx.Err() == nil {
		err := client.Watch(ctx, func(views []control.View) error {
			publish(watchUpdate{views: views, hasViews: true})
			return ctx.Err()
		})
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = io.EOF
		}
		publish(watchUpdate{err: err})
		timer := time.NewTimer(time.Second)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

func (a *dashboard) start(label string, execute func() func()) {
	a.busy = label
	a.message = ""
	go func() {
		complete := execute()
		select {
		case a.results <- complete:
		case <-a.ctx.Done():
		}
	}()
}

func (a *dashboard) perform(label, success string, apply func() error, after func()) {
	a.start(label, func() func() {
		err := apply()
		return func() {
			if err != nil {
				a.message = "Error: " + err.Error()
				return
			}
			a.message = success
			if after != nil {
				after()
			}
		}
	})
}
