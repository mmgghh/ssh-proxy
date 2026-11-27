// Package control serves the local daemon API over a Unix-domain socket.
package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

const SSHConfigNote = "The master uses a generated -F config for SSH settings and policy. It is removed when the attempt ends. Native route values are redacted."

// View carries editable and observed settings. Native SSH options stay in the daemon.
type View struct {
	ID            profile.ID         `json:"id"`
	Name          string             `json:"name"`
	Connection    profile.Connection `json:"connection"`
	Route         profile.Route      `json:"route"`
	Forwards      []profile.Forward  `json:"forwards"`
	Policy        profile.Policy     `json:"policy"`
	Overrides     profile.Overrides  `json:"overrides"`
	Alias         string             `json:"alias,omitempty"`
	ConfigPath    string             `json:"config_path,omitempty"`
	SourceMissing bool               `json:"source_missing,omitempty"`
	Status        supervisor.Status  `json:"status"`
	// AllocatedPorts indexes the pinned session's launch forwards.
	AllocatedPorts    map[int]uint16          `json:"allocated_ports,omitempty"`
	SSHCommands       *supervisor.CommandView `json:"ssh_commands,omitempty"`
	Revision          string                  `json:"revision"`
	InheritedForwards []profile.Forward       `json:"inherited_forwards,omitempty"`
	InheritedPolicy   profile.Policy          `json:"inherited_policy"`
}

func makeView(view supervisor.View) View {
	p := view.Profile
	effective := p.Effective()
	result := View{
		ID: p.ID, Name: p.Name, Connection: effective.Connection, Route: effective.Route,
		Forwards: effective.Forwards, Policy: effective.Policy, Overrides: p.Overrides,
		Status: view.Status, AllocatedPorts: view.AllocatedPorts, SSHCommands: view.SSHCommands, Revision: revision(p),
	}
	inherited := effective
	if p.Overrides.Forwards != nil || p.Overrides.Policy != nil {
		base := p
		base.Overrides.Forwards, base.Overrides.Policy = nil, nil
		inherited = base.Effective()
	}
	result.InheritedForwards, result.InheritedPolicy = inherited.Forwards, inherited.Policy
	if p.Source != nil {
		result.Alias, result.ConfigPath, result.SourceMissing = p.Source.Alias, p.Source.ConfigPath, p.Source.Missing
	} else if p.CommandDestination != nil {
		result.Alias, result.ConfigPath = effective.Alias, effective.ConfigPath
	}
	return result
}

// Changing desired state leaves an in-progress edit valid.
func revision(p profile.Profile) string {
	p.DesiredOn = false
	encoded, _ := json.Marshal(p)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

type Preview struct {
	Token            string                 `json:"token,omitempty"`
	ConfigPath       string                 `json:"config_path"`
	NeedsApproval    bool                   `json:"needs_approval"`
	ResolutionNotice string                 `json:"resolution_notice"`
	Discovery        sshconfig.Discovery    `json:"discovery"`
	Changes          []profile.ImportChange `json:"changes"`
	ChangedOptions   map[string][]string    `json:"changed_options,omitempty"`
}

type registration struct {
	Name        string                      `json:"name"`
	Connection  profile.Connection          `json:"connection"`
	Overrides   profile.Overrides           `json:"overrides"`
	Destination *profile.CommandDestination `json:"command_destination,omitempty"`
}

type edit struct {
	Name      string            `json:"name"`
	Overrides profile.Overrides `json:"overrides"`
	Revision  string            `json:"revision,omitempty"`
}

type previewRequest struct {
	ConfigPath     string   `json:"config_path"`
	Aliases        []string `json:"aliases"`
	Refresh        bool     `json:"refresh"`
	AllowMatchExec bool     `json:"allow_match_exec"`
}

type applyRequest struct {
	Token string `json:"token"`
}

type apiError struct {
	Message string `json:"error"`
}
