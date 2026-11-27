//go:build linux

package tui

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mmgghh/ssh-proxy/internal/profile"
)

type field struct {
	label string
	value string
}

type editorForm struct {
	title, note string
	fields      []field
	selected    int
	cursor      int
	top         int
	submit      func([]string) error
}

func (a *dashboard) openForm(title, note string, fields []field, submit func([]string) error) {
	a.form = &editorForm{title: title, note: note, fields: fields, submit: submit}
	a.form.cursor = len([]rune(fields[0].value))
	a.message = ""
	a.push(screenForm)
}

func (a *dashboard) formKey(key rune) {
	f := a.form
	index := f.selected
	value := []rune(f.fields[index].value)
	cursor := f.cursor
	switch key {
	case '\r', '\n':
		values := make([]string, len(f.fields))
		for i, field := range f.fields {
			values[i] = field.value
		}
		if err := f.submit(values); err != nil {
			a.message = "Error: " + err.Error()
		}
		return
	case '\t', keyDown:
		f.selected = (index + 1) % len(f.fields)
		f.cursor = len([]rune(f.fields[f.selected].value))
		return
	case keyBackTab, keyUp:
		f.selected = (index + len(f.fields) - 1) % len(f.fields)
		f.cursor = len([]rune(f.fields[f.selected].value))
		return
	case 21: // Ctrl-U
		value, cursor = nil, 0
	case keyLeft:
		cursor = maxInt(0, cursor-1)
	case keyRight:
		cursor = clamp(cursor+1, 0, len(value))
	case keyHome:
		cursor = 0
	case keyEnd:
		cursor = len(value)
	case 8, 127:
		if cursor > 0 {
			value = append(value[:cursor-1], value[cursor:]...)
			cursor--
		}
	case keyDelete:
		if cursor < len(value) {
			value = append(value[:cursor], value[cursor+1:]...)
		}
	default:
		if key < 0 || unicode.IsControl(key) || len(value) >= 4096 {
			return
		}
		value = append(value, 0)
		copy(value[cursor+1:], value[cursor:])
		value[cursor] = key
		cursor++
	}
	f.fields[index].value, f.cursor = string(value), cursor
	a.message = ""
}

func (a *dashboard) routeForm() {
	route := a.draft.overrides.Route
	a.openForm("Route", "Jump hosts use [user@]host[:port], separated by commas. Bracket IPv6 before adding a port.",
		[]field{{label: "Mode (inherit/direct/jump)", value: routeMode(route)}, {label: "Jumps", value: jumpList(route.Jumps)}}, func(values []string) error {
			mode := strings.ToLower(strings.TrimSpace(values[0]))
			jumps := strings.TrimSpace(values[1])
			switch mode {
			case "", "inherit", "direct":
				if jumps != "" {
					return fmt.Errorf("clear Jumps for an inherited or direct route")
				}
				route = profile.Route{}
				if mode == "direct" {
					route.Mode = profile.RouteDirect
				}
			case "jump":
				var err error
				route, err = profile.ParseJumpRoute(jumps)
				if err != nil {
					return err
				}
			default:
				return fmt.Errorf("choose inherit, direct or jump")
			}
			a.draft.overrides.Route = route
			a.closeForm()
			return nil
		})
}

func positivePort(value string) (uint16, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("port must be between 1 and 65535")
	}
	return uint16(port), nil
}

func (a *dashboard) draftForwards() []profile.Forward {
	if a.draft.overrides.Forwards != nil {
		return a.draft.overrides.Forwards.Items
	}
	if a.draft.view.Overrides.Forwards != nil {
		return a.draft.view.InheritedForwards
	}
	return a.draft.view.Forwards
}

func (a *dashboard) forwardKey(key rune) {
	n := len(a.draftForwards())
	switch key {
	case 'j', keyDown:
		a.forwardIndex = clamp(a.forwardIndex+1, 0, n-1)
	case 'k', keyUp:
		a.forwardIndex = clamp(a.forwardIndex-1, 0, n-1)
	case 'r':
		if a.draft.overrides.Forwards == nil {
			p := profile.Profile{Overrides: profile.Overrides{Forwards: &profile.ForwardSet{Items: a.draftForwards()}}}
			a.draft.overrides.Forwards = p.Clone().Overrides.Forwards
		}
	case 'i':
		a.draft.overrides.Forwards = nil
		a.forwardIndex = clamp(a.forwardIndex, 0, len(a.draftForwards())-1)
	case 'a':
		if a.draft.overrides.Forwards != nil {
			a.forwardForm(-1)
		}
	case 'e':
		if n > 0 && a.draft.overrides.Forwards != nil {
			a.forwardForm(a.forwardIndex)
		}
	case 'x', keyDelete:
		if n > 0 && a.draft.overrides.Forwards != nil {
			items := a.draft.overrides.Forwards.Items
			a.draft.overrides.Forwards.Items = append(items[:a.forwardIndex], items[a.forwardIndex+1:]...)
			a.forwardIndex = clamp(a.forwardIndex, 0, n-2)
		}
	}
}

func (a *dashboard) forwardForm(index int) {
	kind, endpoints := "local", ""
	if index >= 0 {
		forward := a.draft.overrides.Forwards.Items[index]
		kind, endpoints = string(forward.Kind), forwardSpec(forward)
	}
	a.openForm("Edit forward", "Use a listen port or host:port, then a space and the target host:port when required. Bracket IPv6 hosts.",
		[]field{{label: "Kind (local/remote/dynamic)", value: kind}, {label: "Endpoints", value: endpoints}}, func(values []string) error {
			kind := profile.ForwardKind(strings.ToLower(strings.TrimSpace(values[0])))
			forward, err := profile.ParseForward(kind, values[1])
			if err != nil {
				return err
			}
			forwards := a.draft.overrides.Forwards
			if index < 0 {
				forwards.Items = append(forwards.Items, forward)
				a.forwardIndex = len(forwards.Items) - 1
			} else {
				forwards.Items[index] = forward
			}
			a.closeForm()
			return nil
		})
}

func (a *dashboard) policyForm() {
	mode, policy := "inherit", a.draft.view.Policy
	if a.draft.view.Overrides.Policy != nil {
		policy = a.draft.view.InheritedPolicy
	}
	if a.draft.overrides.Policy != nil {
		mode, policy = "override", *a.draft.overrides.Policy
	}
	probeAddress, probePath := "", ""
	probe := profile.ProbePolicy{Interval: 10 * time.Second, Timeout: 2 * time.Second, FailureThreshold: 3}
	if policy.Probe != nil {
		probe = *policy.Probe
		probeAddress, probePath = probe.Endpoint.String(), probe.Path
	}
	a.openForm("Policy", "Override starts with the effective policy. Durations use units like 10s or 1m. Blank probe address disables it.",
		[]field{
			{label: "Mode (inherit/override)", value: mode},
			{label: "Keepalive interval", value: policy.Keepalive.Interval.String()},
			{label: "Keepalive count", value: strconv.Itoa(policy.Keepalive.Count)},
			{label: "Retry enabled", value: strconv.FormatBool(policy.Retry.Enabled)},
			{label: "Retry initial delay", value: policy.Retry.InitialDelay.String()},
			{label: "Retry max delay", value: policy.Retry.MaxDelay.String()},
			{label: "Retry stable after", value: policy.Retry.StableAfter.String()},
			{label: "Retry jitter", value: strconv.FormatFloat(policy.Retry.Jitter, 'f', -1, 64)},
			{label: "Probe address (host:port)", value: probeAddress},
			{label: "Probe HTTP path", value: probePath},
			{label: "Probe interval", value: probe.Interval.String()},
			{label: "Probe timeout", value: probe.Timeout.String()},
			{label: "Probe failure threshold", value: strconv.Itoa(probe.FailureThreshold)},
		}, func(values []string) error {
			for i := range values {
				values[i] = strings.TrimSpace(values[i])
			}
			switch strings.ToLower(values[0]) {
			case "inherit":
				a.draft.overrides.Policy = nil
			case "override":
				policy, err := parsePolicy(values)
				if err != nil {
					return err
				}
				a.draft.overrides.Policy = &policy
			default:
				return fmt.Errorf("choose inherit or override")
			}
			a.closeForm()
			return nil
		})
}

func parsePolicy(v []string) (profile.Policy, error) {
	var p profile.Policy
	var err error
	if v[8] != "" {
		host, port, err := net.SplitHostPort(v[8])
		if err != nil {
			return p, fmt.Errorf("probe address must be host:port")
		}
		probePort, err := positivePort(port)
		if err != nil {
			return p, fmt.Errorf("probe address: %w", err)
		}
		threshold, err := strconv.Atoi(v[12])
		if err != nil {
			return p, fmt.Errorf("probe failure threshold must be an integer")
		}
		p.Probe = &profile.ProbePolicy{Endpoint: profile.Endpoint{Host: host, Port: probePort},
			Path: v[9], FailureThreshold: threshold}
	}
	if p.Keepalive.Count, err = strconv.Atoi(v[2]); err != nil {
		return p, fmt.Errorf("keepalive count must be an integer")
	}
	if p.Retry.Enabled, err = strconv.ParseBool(v[3]); err != nil {
		return p, fmt.Errorf("retry enabled must be true or false")
	}
	if p.Retry.Jitter, err = strconv.ParseFloat(v[7], 64); err != nil {
		return p, fmt.Errorf("retry jitter must be a number")
	}
	type durationField struct {
		index int
		label string
		dest  *time.Duration
	}
	durations := []durationField{
		{1, "Keepalive interval", &p.Keepalive.Interval},
		{4, "Retry initial delay", &p.Retry.InitialDelay},
		{5, "Retry max delay", &p.Retry.MaxDelay},
		{6, "Retry stable after", &p.Retry.StableAfter},
	}
	if p.Probe != nil {
		durations = append(durations, durationField{10, "Probe interval", &p.Probe.Interval},
			durationField{11, "Probe timeout", &p.Probe.Timeout})
	}
	for _, duration := range durations {
		*duration.dest, err = time.ParseDuration(v[duration.index])
		if err != nil {
			return p, fmt.Errorf("%s needs a duration like 10s or 1m", duration.label)
		}
	}
	candidate := profile.Profile{ID: "policy", Name: "policy", Manual: profile.Connection{Host: "localhost"},
		Overrides: profile.Overrides{Policy: &p}}
	return p, candidate.Validate()
}
