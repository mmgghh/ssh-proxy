//go:build linux

package tui

import (
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mmgghh/ssh-proxy/internal/control"
	"github.com/mmgghh/ssh-proxy/internal/profile"
	"github.com/mmgghh/ssh-proxy/internal/sshconfig"
	"github.com/mmgghh/ssh-proxy/internal/supervisor"
)

type panel struct {
	title, help string
	lines       []string
	anchor      int
}

func (a *dashboard) draw(output io.Writer) error {
	p := a.panel()
	header := "SSH Proxy / " + p.title
	if a.rows == 1 {
		if a.message != "" {
			header = a.message
		} else if a.watchMessage != "" {
			header = a.watchMessage
		}
		_, err := io.WriteString(output, "\x1b[H\x1b[2J"+clip(header, a.cols))
		return err
	}

	var footer []string
	if a.message != "" {
		footer = append(footer, wrap(a.message, a.cols)...)
	}
	if a.busy != "" {
		footer = append(footer, a.busy+"…")
	}
	if a.watchMessage != "" {
		footer = append(footer, a.watchMessage)
	}
	footer = append(footer, wrap(p.help, a.cols)...)
	maxFooter := maxInt(1, minInt(5, a.rows-3))
	if len(footer) > maxFooter {
		footer = footer[:maxFooter]
	}
	available := maxInt(0, a.rows-1-len(footer))
	top := &a.scroll
	switch a.current() {
	case screenProfiles:
		top = &a.profileTop
	case screenForm:
		top = &a.form.top
	}
	*top = clamp(*top, 0, len(p.lines)-available)
	if p.anchor >= 0 {
		*top = clamp(*top, p.anchor-available+1, p.anchor)
	}
	var frame strings.Builder
	frame.WriteString("\x1b[H\x1b[2J\x1b[1m")
	frame.WriteString(clip(header, a.cols))
	frame.WriteString("\x1b[0m")
	for i := 0; i < available; i++ {
		frame.WriteString("\r\n")
		if j := *top + i; j < len(p.lines) {
			frame.WriteString(clip(p.lines[j], a.cols))
		}
	}
	for _, line := range footer {
		frame.WriteString("\r\n")
		frame.WriteString(clip(line, a.cols))
	}
	_, err := io.WriteString(output, frame.String())
	return err
}

func (a *dashboard) panel() panel {
	switch a.current() {
	case screenDetails:
		return a.detailsPanel()
	case screenEdit:
		return a.editPanel()
	case screenForm:
		return a.formPanel()
	case screenForwards:
		return a.forwardsPanel()
	case screenReview:
		return a.reviewPanel()
	case screenHistory:
		return a.historyPanel()
	default:
		return a.listPanel()
	}
}

const profileActions = "o On  x Off  r Reconnect  e Edit  h History  n Register  i Import  u Refresh  q Quit"

func (a *dashboard) listPanel() panel {
	p := panel{title: "Profiles", help: "↑↓ Select  Enter Details  " + profileActions, anchor: -1}
	if len(a.views) == 0 {
		p.lines = []string{"", "No profiles. Use n to register or i to import."}
		return p
	}
	p.lines = []string{"    Desired  Observed   Profile"}
	for i, view := range a.views {
		mark := "  "
		if i == a.selected {
			mark = "> "
			p.anchor = i + 1
		}
		attention := ""
		if view.SourceMissing {
			attention = "[source missing] "
		}
		name := view.Name
		if view.Alias != "" && view.Alias != view.Name {
			name += " (" + view.Alias + ")"
		}
		p.lines = append(p.lines, fmt.Sprintf("%s  %-7s  %-8s   %s%s", mark, desiredState(view.Status), observedState(view.Status), attention, name))
	}
	return p
}

func (a *dashboard) detailsPanel() panel {
	p := panel{title: "Details", help: "↑↓ Profile  PgUp/PgDn Scroll  Esc Back  " + profileActions, anchor: -1}
	if len(a.views) == 0 {
		p.lines = []string{"No profiles"}
		return p
	}
	v := a.views[a.selected]
	p.title = v.Name
	if v.SourceMissing {
		p.title = "Source missing / " + p.title
	}
	p.lines = []string{
		fmt.Sprintf("Desired %s  |  Observed %s  |  Health %s", desiredState(v.Status), observedState(v.Status), v.Status.Health),
		"ID  " + string(v.ID),
		"Connection  " + connectionText(v.Connection),
	}
	if v.Status.LastError != supervisor.FailureNone {
		p.lines = append(p.lines, "Last error  "+string(v.Status.LastError))
	}
	if !v.Status.RetryAt.IsZero() {
		p.lines = append(p.lines, "Retry at  "+v.Status.RetryAt.Local().Format(time.RFC3339))
	}
	if v.Alias != "" {
		source := "SSH alias  " + v.Alias
		if v.ConfigPath != "" {
			source = fmt.Sprintf("Source  %s (%s)", v.Alias, v.ConfigPath)
		}
		if v.SourceMissing {
			source += " [missing]"
		}
		p.lines = append(p.lines, source)
	}
	identity := v.Overrides.IdentityFile
	if identity == "" {
		identity = "inherited"
	}
	p.lines = append(p.lines, "Identity file  "+identity)
	p.lines = append(p.lines, "Route  "+routeText(v.Route))
	p.lines = append(p.lines, forwardLines(v.Forwards)...)
	if len(v.AllocatedPorts) != 0 {
		p.lines = append(p.lines, allocatedPortsLine(v.AllocatedPorts))
	}
	if v.SSHCommands != nil {
		p.lines = append(p.lines, "", v.SSHCommands.Label())
		p.lines = append(p.lines, wrap(control.SSHConfigNote, a.cols)...)
		for _, command := range v.SSHCommands.Commands {
			p.lines = append(p.lines, wrapCommand(command, a.cols)...)
		}
		p.lines = append(p.lines, "")
	}
	p.lines = append(p.lines, policyLines(v.Policy)...)
	return p
}

func (a *dashboard) editPanel() panel {
	d := a.draft
	p := panel{
		title: "Edit " + d.view.Name, help: "n Name  r Route  i Identity file  f Forwards  p Policy  s Save  Esc Cancel", anchor: -1,
		lines: []string{"Name  " + d.name, "Route  " + routeText(d.overrides.Route)},
	}
	identity := d.overrides.IdentityFile
	if identity == "" {
		identity = "inherited"
	}
	p.lines = append(p.lines, "Identity file  "+identity)
	if d.overrides.Forwards == nil {
		p.lines = append(p.lines, "Forwards  inherited")
	} else {
		p.lines = append(p.lines, fmt.Sprintf("Forwards  %d replacement entries", len(d.overrides.Forwards.Items)))
	}
	if d.overrides.Policy == nil {
		p.lines = append(p.lines, "Policy  inherited")
	} else {
		p.lines = append(p.lines, "Policy  override")
	}
	if d.view.Status.DesiredOn {
		p.lines = append(p.lines, "", "Use Reconnect to apply settings to an active tunnel.")
	}
	return p
}

func (a *dashboard) formPanel() panel {
	f := a.form
	p := panel{
		title: f.title, help: "Tab/Shift-Tab Field  Ctrl-U Clear field  Enter Submit  Esc Back", anchor: -1,
		lines: wrap(f.note, a.cols),
	}
	for i, field := range f.fields {
		mark := "  "
		value := field.value
		if f.selected == i {
			mark = "> "
			p.anchor = len(p.lines)
			runes := []rune(value)
			head := clip(mark+field.label+"  ", maxInt(0, a.cols-3))
			start := f.cursor
			room := maxInt(0, a.cols-textWidth(head)-2)
			for start > 0 && room >= runeWidth(runes[start-1]) {
				start--
				room -= runeWidth(runes[start])
			}
			if start > 0 {
				head += "…"
			}
			p.lines = append(p.lines, head+string(runes[start:f.cursor])+"▏"+string(runes[f.cursor:]))
			continue
		}
		p.lines = append(p.lines, mark+field.label+"  "+value)
	}
	return p
}

func (a *dashboard) forwardsPanel() panel {
	p := panel{title: "Inherited forwards", help: "r Replace using these forwards  Esc Back", anchor: -1}
	if a.draft.overrides.Forwards != nil {
		p.title = "Replacement forwards"
		p.help = "↑↓ Select  a Add  e Edit  x Remove  i Inherit  Esc Back"
	}
	for i, forward := range a.draftForwards() {
		mark := "  "
		if i == a.forwardIndex {
			p.anchor, mark = i, "> "
		}
		p.lines = append(p.lines, mark+string(forward.Kind)+" "+forwardSpec(forward))
	}
	if len(p.lines) == 0 {
		p.lines = []string{"No forwards"}
	}
	return p
}

func (a *dashboard) historyPanel() panel {
	p := panel{title: "History for " + a.historyName, help: "↑↓ or PgUp/PgDn Scroll  Esc Back", anchor: -1}
	for i := len(a.history) - 1; i >= 0; i-- {
		event := a.history[i]
		p.lines = append(p.lines, fmt.Sprintf("%s  %s  %s  %s", event.At.Local().Format(time.RFC3339), event.State, event.Health, event.Failure))
	}
	if len(p.lines) == 0 {
		p.lines = []string{"No recent events"}
	}
	return p
}

func (a *dashboard) reviewPanel() panel {
	preview := a.review.preview
	p := panel{title: "Import review", help: "↑↓ or PgUp/PgDn Scroll  Esc Back", anchor: -1}
	if a.review.options.Refresh {
		p.title = "Refresh review"
	}
	if preview.NeedsApproval {
		p.help = "y Allow Match exec for this preview  ↑↓ Scroll  Esc Back"
		p.lines = append(p.lines, wrap("Resolution may execute Match exec from SSH config. Continue only if you trust it.", a.cols)...)
	} else if preview.Token != "" {
		p.help = "a Apply  ↑↓ or PgUp/PgDn Scroll  Esc Back"
	} else {
		p.lines = append(p.lines, "Preview cannot be applied.")
	}
	p.lines = append(p.lines, wrap("Config  "+preview.ConfigPath, a.cols)...)
	p.lines = append(p.lines, wrap(preview.ResolutionNotice, a.cols)...)
	for _, change := range preview.Changes {
		p.lines = append(p.lines, fmt.Sprintf("%s  %s", change.Kind, change.Alias))
		if change.Previous != nil {
			p.lines = append(p.lines, baselineLines("Previous", change.Previous)...)
		}
		if change.Baseline != nil {
			p.lines = append(p.lines, baselineLines("Resolved", change.Baseline)...)
		}
		if change.Error != "" {
			p.lines = append(p.lines, wrap("  Error: "+change.Error, a.cols)...)
		}
		if names := preview.ChangedOptions[change.Alias]; len(names) > 0 {
			p.lines = append(p.lines, wrap("  Changed SSH options: "+strings.Join(names, ", "), a.cols)...)
		}
		for _, conflict := range change.Conflicts {
			p.lines = append(p.lines, wrap("  Conflict: "+conflict, a.cols)...)
		}
		for _, diagnostic := range change.Diagnostics {
			p.lines = append(p.lines, wrap(diagnosticText(diagnostic), a.cols)...)
		}
	}
	if len(preview.Changes) == 0 {
		for _, alias := range preview.Discovery.Aliases {
			label := alias.Name
			if alias.Conditional {
				label += " [conditional]"
			}
			p.lines = append(p.lines, label)
		}
	}
	for _, diagnostic := range preview.Discovery.Diagnostics {
		p.lines = append(p.lines, wrap(diagnosticText(diagnostic), a.cols)...)
	}
	return p
}

func baselineLines(label string, baseline *profile.Baseline) []string {
	lines := []string{"  " + label + "  " + connectionText(baseline.Connection)}
	for _, forward := range baseline.Forwards {
		lines = append(lines, "    "+string(forward.Kind)+" "+forwardSpec(forward))
	}
	return lines
}

func diagnosticText(d sshconfig.Diagnostic) string {
	if d.Path == "" {
		return d.Message
	}
	if d.Line > 0 {
		return fmt.Sprintf("%s:%d  %s", d.Path, d.Line, d.Message)
	}
	return d.Path + "  " + d.Message
}

func forwardLines(forwards []profile.Forward) []string {
	lines := []string{"Configured forwards"}
	if len(forwards) == 0 {
		return append(lines, "  None")
	}
	for _, forward := range forwards {
		lines = append(lines, "  "+string(forward.Kind)+" "+forwardSpec(forward))
	}
	return lines
}

func allocatedPortsLine(allocated map[int]uint16) string {
	indices := make([]int, 0, len(allocated))
	for index := range allocated {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	ports := make([]string, len(indices))
	for i, index := range indices {
		ports[i] = fmt.Sprintf("#%d %d", index+1, allocated[index])
	}
	return "Session allocated ports  " + strings.Join(ports, ", ")
}

func policyLines(p profile.Policy) []string {
	lines := []string{
		fmt.Sprintf("Keepalive  %s × %d", p.Keepalive.Interval, p.Keepalive.Count),
	}
	if p.Retry.Enabled {
		lines = append(lines, fmt.Sprintf("Retry  %s–%s, stable after %s, jitter %g", p.Retry.InitialDelay, p.Retry.MaxDelay, p.Retry.StableAfter, p.Retry.Jitter))
	} else {
		lines = append(lines, "Retry  disabled")
	}
	if p.Probe != nil {
		lines = append(lines, fmt.Sprintf("Health probe  %s%s every %s, timeout %s, threshold %d",
			p.Probe.Endpoint, p.Probe.Path, p.Probe.Interval, p.Probe.Timeout, p.Probe.FailureThreshold))
	} else {
		lines = append(lines, "Health probe  disabled")
	}
	return lines
}

func desiredState(status supervisor.Status) string {
	if status.DesiredOn {
		return "on"
	}
	return "off"
}

func observedState(status supervisor.Status) string {
	if status.State == "" {
		return string(supervisor.StateOff)
	}
	return string(status.State)
}

func routeMode(route profile.Route) string {
	if route.Mode == profile.RouteInherit {
		return "inherit"
	}
	return string(route.Mode)
}

func routeText(route profile.Route) string {
	mode := routeMode(route)
	if len(route.Jumps) > 0 {
		mode += "  " + jumpList(route.Jumps)
	}
	return mode
}

func jumpList(jumps []profile.Connection) string {
	hosts := make([]string, len(jumps))
	for i, jump := range jumps {
		hosts[i] = connectionText(jump)
	}
	return strings.Join(hosts, ", ")
}

func connectionText(conn profile.Connection) string {
	host := conn.Host
	if conn.Port != 0 {
		host = net.JoinHostPort(host, strconv.Itoa(int(conn.Port)))
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if conn.User != "" {
		host = conn.User + "@" + host
	}
	return host
}

func forwardSpec(forward profile.Forward) string {
	spec := forward.Listen.String()
	if forward.Target != nil {
		spec += " " + forward.Target.String()
	}
	return spec
}

func wrap(value string, cols int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(value) {
		if line == "" {
			line = word
		} else if textWidth(line)+1+textWidth(word) <= cols {
			line += " " + word
		} else {
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func wrapCommand(command string, cols int) []string {
	var lines []string
	start, width := 0, 0
	for i, r := range command {
		cells := runeWidth(r)
		if width+cells > cols && i > start {
			lines = append(lines, command[start:i])
			start, width = i, 0
		}
		width += cells
	}
	return append(lines, command[start:])
}

func clip(line string, columns int) string {
	var result strings.Builder
	for _, r := range line {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			r = '�'
		}
		columns -= runeWidth(r)
		if columns < 0 {
			break
		}
		result.WriteRune(r)
	}
	return result.String()
}

func textWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeWidth(r)
	}
	return w
}

func runeWidth(r rune) int {
	switch {
	case unicode.Is(unicode.Mn, r), unicode.Is(unicode.Me, r):
		return 0
	case r >= 0x1100 && (r <= 0x115f || r == 0x2329 || r == 0x232a ||
		r >= 0x2e80 && r <= 0xa4cf || r >= 0xac00 && r <= 0xd7a3 ||
		r >= 0xf900 && r <= 0xfaff || r >= 0xfe10 && r <= 0xfe6f ||
		r >= 0xff01 && r <= 0xff60 || r >= 0xffe0 && r <= 0xffe6 ||
		r >= 0x1f300 && r <= 0x1faff || r >= 0x20000):
		return 2
	default:
		return 1
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
