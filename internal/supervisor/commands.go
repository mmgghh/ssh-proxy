package supervisor

import (
	"context"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

// CommandView describes the planned startup or commands launched in the latest
// attempt. Command strings are shell-quoted and redacted by the transport.
type CommandView struct {
	Recorded bool     `json:"recorded"`
	Commands []string `json:"commands"`
}

func (v CommandView) Label() string {
	if v.Recorded {
		return "Recorded SSH commands (latest attempt)"
	}
	return "Planned SSH commands (config and socket placeholders)"
}

// CommandTransport can describe startup and report each command it launches.
type CommandTransport interface {
	Transport
	PlannedCommands(profile.Effective) []string
	StartObserved(context.Context, profile.ID, profile.Effective, func(string)) (Session, error)
}

func (r *Runtime) startAttempt(ctx context.Context, settings profile.Effective) (Session, error) {
	transport, ok := r.transport.(CommandTransport)
	if !ok {
		return r.transport.Start(ctx, r.id, settings)
	}
	return transport.StartObserved(ctx, r.id, settings, func(command string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.commands = append(r.commands, command)
	})
}
