//go:build linux

package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

type screen int

const (
	screenProfiles screen = iota
	screenDetails
	screenEdit
	screenForm
	screenForwards
	screenHistory
	screenReview
)

type editDraft struct {
	view      control.View
	name      string
	overrides profile.Overrides
}

type importReview struct {
	path    string
	options profile.ImportOptions
	preview control.Preview
}

type dashboard struct {
	ctx     context.Context
	client  dashboardAPI
	results chan func()

	cols, rows   int
	views        []control.View
	selected     int
	profileTop   int
	scroll       int
	screens      []screen
	busy         string
	message      string
	watchMessage string

	draft        editDraft
	form         *editorForm
	forwardIndex int
	history      []supervisor.Event
	historyName  string
	review       importReview
	pasting      bool
}

func (a *dashboard) current() screen {
	if len(a.screens) == 0 {
		return screenProfiles
	}
	return a.screens[len(a.screens)-1]
}

func (a *dashboard) push(next screen) {
	a.screens = append(a.screens, next)
	a.scroll = 0
}

func (a *dashboard) back() {
	if len(a.screens) > 0 {
		a.screens = a.screens[:len(a.screens)-1]
	}
	a.scroll = 0
	a.message = ""
}

func (a *dashboard) closeForm() {
	a.form = nil
	a.back()
}

func (a *dashboard) setViews(views []control.View) {
	var id profile.ID
	if len(a.views) > 0 {
		id = a.views[a.selected].ID
	}
	a.views = views
	a.selected = clamp(a.selected, 0, len(views)-1)
	for i, view := range views {
		if view.ID == id {
			a.selected = i
			return
		}
	}
}

func (a *dashboard) handleKey(key rune) (quit bool) {
	switch key {
	case 3:
		return true
	case keyPasteStart:
		a.pasting = true
		return false
	case keyPasteEnd:
		a.pasting = false
		return false
	}
	if a.pasting && (a.current() != screenForm || key < 32) {
		return false
	}
	if a.current() == screenForm && a.busy == "" && key != keyEscape {
		a.formKey(key)
		return false
	}
	if key == 'q' {
		return true
	}
	if a.busy != "" {
		if a.current() == screenProfiles || a.current() == screenDetails {
			switch key {
			case 'j', 'k', keyUp, keyDown, keyPageUp, keyPageDown, 'd', '\r', '\n':
				a.profileKey(key)
			}
		}
		return false
	}
	if key == keyEscape && a.current() != screenProfiles {
		if a.current() == screenForm {
			a.closeForm()
		} else {
			a.back()
		}
		return false
	}
	switch a.current() {
	case screenProfiles, screenDetails:
		a.profileKey(key)
	case screenEdit:
		a.editKey(key)
	case screenForwards:
		a.forwardKey(key)
	case screenHistory:
		a.scrollKey(key)
	case screenReview:
		a.reviewKey(key)
	}
	return false
}

func (a *dashboard) profileKey(key rune) {
	if a.current() == screenDetails {
		switch key {
		case 'd', '\r', '\n':
			a.back()
			return
		case keyPageDown, keyPageUp:
			a.scrollKey(key)
			return
		}
	}
	switch key {
	case 'n':
		a.registerForm()
		return
	case 'i', 'u':
		a.importForm(key == 'u')
		return
	}
	if len(a.views) == 0 {
		return
	}
	view := a.views[a.selected]
	switch key {
	case 'j', keyDown:
		a.selected = clamp(a.selected+1, 0, len(a.views)-1)
		a.scroll = 0
	case 'k', keyUp:
		a.selected = clamp(a.selected-1, 0, len(a.views)-1)
		a.scroll = 0
	case keyPageDown, keyPageUp:
		size := maxInt(1, a.rows-7)
		if key == keyPageUp {
			size = -size
		}
		a.selected = clamp(a.selected+size, 0, len(a.views)-1)
	case 'd', '\r', '\n':
		a.push(screenDetails)
	case 'e':
		a.draft = editDraft{
			view: view, name: view.Name,
			overrides: (profile.Profile{Overrides: view.Overrides}).Clone().Overrides,
		}
		a.message = ""
		a.push(screenEdit)
	case 'o', 'x':
		on := key == 'o'
		verb := "off"
		if on {
			verb = "on"
		}
		a.perform("Requesting "+verb, "Requested "+verb+" for "+view.Name,
			func() error { return a.client.SetDesired(a.ctx, view.ID, on) }, nil)
	case 'r':
		a.perform("Requesting reconnect", "Requested reconnect for "+view.Name,
			func() error { return a.client.Reconnect(a.ctx, view.ID) }, nil)
	case 'h':
		a.start("Loading history", func() func() {
			events, err := a.client.History(a.ctx, view.ID)
			return func() {
				if err != nil {
					a.message = "Error: " + err.Error()
					return
				}
				a.history, a.historyName = events, view.Name
				a.push(screenHistory)
			}
		})
	}
}

func (a *dashboard) scrollKey(key rune) {
	switch key {
	case 'j', keyDown:
		a.scroll++
	case 'k', keyUp:
		a.scroll = maxInt(0, a.scroll-1)
	case keyPageDown:
		a.scroll += maxInt(1, a.rows-7)
	case keyPageUp:
		a.scroll = maxInt(0, a.scroll-maxInt(1, a.rows-7))
	case keyHome:
		a.scroll = 0
	}
}

func (a *dashboard) importForm(refresh bool) {
	title := "Import"
	if refresh {
		title = "Refresh"
	}
	a.openForm(title, "Blank config path uses the default. Blank aliases includes every alias.",
		[]field{{label: "SSH config path"}, {label: "Aliases (space separated)"}}, func(values []string) error {
			path, err := absoluteConfigPath(values[0])
			if err != nil {
				return err
			}
			a.closeForm()
			a.review = importReview{
				path:    path,
				options: profile.ImportOptions{Refresh: refresh, Aliases: strings.Fields(values[1])},
			}
			a.preview(false)
			return nil
		})
}

func absoluteConfigPath(value string) (string, error) {
	path := value
	if path == "" {
		return "", nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(path, "~"), "/"))
	}
	return filepath.Abs(path)
}

func (a *dashboard) preview(allowExec bool) {
	path, options := a.review.path, a.review.options
	options.AllowMatchExec = allowExec
	a.start("Preparing preview", func() func() {
		preview, err := a.client.Preview(a.ctx, path, options)
		return func() {
			if err != nil {
				a.message = "Error: " + err.Error()
				if len(preview.Discovery.Aliases) == 0 && len(preview.Discovery.Diagnostics) == 0 && len(preview.Changes) == 0 {
					return
				}
				preview.Token = ""
			}
			a.review.preview = preview
			if a.current() != screenReview {
				a.push(screenReview)
			}
			a.scroll = 0
		}
	})
}

func (a *dashboard) reviewKey(key rune) {
	p := a.review.preview
	switch {
	case key == 'y' && p.NeedsApproval:
		a.preview(true)
	case key == 'a' && p.Token != "" && !p.NeedsApproval:
		a.perform("Applying preview", "Applied import", func() error {
			return a.client.Apply(a.ctx, p.Token)
		}, func() {
			a.screens = nil
			a.review = importReview{}
		})
	default:
		a.scrollKey(key)
	}
}

func (a *dashboard) registerForm() {
	a.openForm("Register profile", "New profiles start off.",
		[]field{{label: "Name"}, {label: "Host"}, {label: "User"}, {label: "Port", value: "22"}, {label: "Identity file (optional)"}}, func(values []string) error {
			name := strings.TrimSpace(values[0])
			conn := profile.Connection{Host: strings.TrimSpace(values[1]), User: strings.TrimSpace(values[2])}
			if port := strings.TrimSpace(values[3]); port != "" {
				var err error
				conn.Port, err = positivePort(port)
				if err != nil {
					return err
				}
			}
			identity, err := profile.ResolveIdentityFile(values[4])
			if err != nil {
				return err
			}
			overrides := profile.Overrides{IdentityFile: identity}
			if err := (profile.Profile{ID: "new", Name: name, Manual: conn, Overrides: overrides}).Validate(); err != nil {
				return err
			}
			a.start("Registering profile", func() func() {
				view, err := a.client.Register(a.ctx, name, conn, overrides)
				return func() {
					if err != nil {
						a.message = "Error: " + err.Error()
						return
					}
					a.closeForm()
					for i, current := range a.views {
						if current.ID == view.ID {
							a.selected = i
						}
					}
					a.message = "Registered " + view.Name
				}
			})
			return nil
		})
}

func (a *dashboard) editKey(key rune) {
	switch key {
	case 'n':
		a.openForm("Profile name", "", []field{{label: "Name", value: a.draft.name}}, func(values []string) error {
			name := strings.TrimSpace(values[0])
			if name == "" {
				return fmt.Errorf("enter a profile name")
			}
			a.draft.name = name
			a.closeForm()
			return nil
		})
	case 'r':
		a.routeForm()
	case 'i':
		a.openForm("Destination identity", "Clear this field to inherit OpenSSH identity settings.",
			[]field{{label: "Identity file", value: a.draft.overrides.IdentityFile}}, func(values []string) error {
				path, err := profile.ResolveIdentityFile(values[0])
				if err != nil {
					return err
				}
				a.draft.overrides.IdentityFile = path
				a.closeForm()
				return nil
			})
	case 'f':
		a.forwardIndex = 0
		a.message = ""
		a.push(screenForwards)
	case 'p':
		a.policyForm()
	case 's':
		draft := a.draft
		candidate := profile.Profile{ID: draft.view.ID, Name: draft.name, Manual: draft.view.Connection, Overrides: draft.overrides}
		if err := candidate.Validate(); err != nil {
			a.message = "Error: " + err.Error()
			return
		}
		a.perform("Saving profile", "Saved profile "+draft.name, func() error {
			return a.client.EditReviewed(a.ctx, draft.view, draft.name, draft.overrides)
		}, func() {
			a.screens = a.screens[:len(a.screens)-1]
		})
	}
}

func clamp(value, low, high int) int {
	if value > high {
		value = high
	}
	return maxInt(low, value)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
