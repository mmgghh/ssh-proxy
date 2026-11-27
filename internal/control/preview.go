package control

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
)

func (a *api) preview(w http.ResponseWriter, r *http.Request) {
	var in previewRequest
	if err := readJSON(w, r, &in); err != nil {
		writeOperation(w, err)
		return
	}
	if in.ConfigPath == "" {
		path, err := sshconfig.DefaultConfigPath()
		if err != nil {
			writeOperation(w, err)
			return
		}
		in.ConfigPath = path
	} else if !filepath.IsAbs(in.ConfigPath) {
		writeOperation(w, errors.New("SSH config path must be absolute"))
		return
	}

	select {
	case a.resolving <- struct{}{}:
		defer func() { <-a.resolving }()
	default:
		writeError(w, http.StatusServiceUnavailable, errors.New("too many active import previews; try again"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), previewTimeout)
	defer cancel()
	state := a.Manager.State()
	preview, err := a.Importer.Preview(ctx, state, in.ConfigPath, profile.ImportOptions{
		Aliases: in.Aliases, Refresh: in.Refresh, AllowMatchExec: in.AllowMatchExec,
	})
	if err != nil {
		writeOperation(w, err)
		return
	}

	review := Preview{
		ConfigPath: preview.ConfigPath, NeedsApproval: preview.NeedsApproval,
		ResolutionNotice: preview.ResolutionNotice, Discovery: preview.Discovery,
		Changes: make([]profile.ImportChange, 0, len(preview.Changes)),
	}
	for _, change := range preview.Changes {
		if names := changedOptions(change.Previous, change.Baseline); len(names) > 0 {
			if review.ChangedOptions == nil {
				review.ChangedOptions = make(map[string][]string)
			}
			review.ChangedOptions[change.Alias] = names
		}
		change.Previous = redact(change.Previous)
		change.Baseline = redact(change.Baseline)
		review.Changes = append(review.Changes, change)
	}
	// Validate the dry run against the very state used to compute the review.
	// The supervisor will separately check for overlapping changes on apply.
	if _, err := preview.Apply(state); err == nil {
		token, err := profile.NewID()
		if err != nil {
			writeOperation(w, err)
			return
		}
		review.Token = string(token)
		a.previews.insert(token, preview, time.Now())
	}
	writeJSON(w, http.StatusOK, review)
}

func changedOptions(before, after *profile.Baseline) []string {
	if before == nil || after == nil {
		return nil
	}
	var changed []string
	for key, values := range before.Options {
		if !reflect.DeepEqual(values, after.Options[key]) {
			changed = append(changed, key)
		}
	}
	for key := range after.Options {
		if _, existed := before.Options[key]; !existed {
			changed = append(changed, key)
		}
	}
	sort.Strings(changed)
	return changed
}

func redact(base *profile.Baseline) *profile.Baseline {
	if base == nil {
		return nil
	}
	return &profile.Baseline{Connection: base.Connection, Forwards: base.Forwards}
}

func (a *api) apply(w http.ResponseWriter, r *http.Request) {
	var in applyRequest
	if err := readJSON(w, r, &in); err != nil {
		writeOperation(w, err)
		return
	}
	preview, ok := a.previews.take(profile.ID(in.Token), time.Now())
	if !ok {
		writeOperation(w, errors.New("preview token is unknown, expired, or already used; create a new preview"))
		return
	}
	a.edits.Lock()
	err := a.Manager.Apply(preview)
	a.edits.Unlock()
	writeOperation(w, err)
}
