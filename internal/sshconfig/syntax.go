package sshconfig

import (
	"errors"
	"strings"
)

const sshWhitespace = " \t\r\n"

// SplitOption separates an SSH -o operand into its option name and value.
func SplitOption(raw string) (key, value string) {
	raw = strings.TrimSpace(raw)
	i := strings.IndexAny(raw, "= \t")
	if i < 1 {
		return "", ""
	}
	return strings.ToLower(raw[:i]), strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw[i:]), "="))
}

func configDirective(line string) (key, rest string) {
	line = strings.Trim(strings.SplitN(line, "\x00", 2)[0], sshWhitespace+"\f")
	if line == "" || line[0] == '#' {
		return "", ""
	}
	end := strings.IndexAny(line, sshWhitespace+"=")
	if end < 0 {
		return strings.ToLower(line), ""
	}
	key = strings.ToLower(line[:end])
	rest = strings.TrimLeft(line[end:], sshWhitespace)
	return key, strings.TrimLeft(strings.TrimPrefix(rest, "="), sshWhitespace)
}

func configArguments(line string) ([]string, error) {
	var args []string
	for i := 0; i < len(line); {
		if line[i] == ' ' || line[i] == '\t' {
			i++
			continue
		}
		if line[i] == '#' {
			break
		}
		var arg strings.Builder
		var quote byte
		for i < len(line) {
			c := line[i]
			if quote == 0 && (c == ' ' || c == '\t') {
				break
			}
			switch {
			case c == '\\' && i+1 < len(line) && (strings.ContainsRune("\\\"'", rune(line[i+1])) || (quote == 0 && line[i+1] == ' ')):
				i++
				arg.WriteByte(line[i])
			case quote == 0 && (c == '\'' || c == '"'):
				quote = c
			case c == quote:
				quote = 0
			default:
				arg.WriteByte(c)
			}
			i++
		}
		if quote != 0 {
			return nil, errors.New("unterminated quote")
		}
		args = append(args, arg.String())
	}
	return args, nil
}

func hasMatchExec(rest string) bool {
	for rest != "" {
		var name string
		name, rest = matchToken(rest)
		if name == "" || name[0] == '#' {
			return false
		}
		switch strings.ToLower(strings.TrimPrefix(name, "!")) {
		case "exec":
			return true
		case "all":
			return false
		case "canonical", "final":
		default:
			_, rest = matchToken(rest)
		}
	}
	return false
}

// OpenSSH parses Match conditions separately from the normal argument list,
// splitting on a single '=' and recognizing only double quotes.
func matchToken(text string) (string, string) {
	end := strings.IndexAny(text, sshWhitespace+"=\"")
	if end < 0 {
		return text, ""
	}
	if text[end] == '"' {
		start := end + 1
		n := strings.IndexByte(text[start:], '"')
		if n < 0 {
			return "", ""
		}
		return text[:end] + text[start:start+n], strings.TrimLeft(text[start+n+1:], sshWhitespace)
	}
	rest := strings.TrimLeft(text[end:], sshWhitespace)
	return text[:end], strings.TrimLeft(strings.TrimPrefix(rest, "="), sshWhitespace)
}

func matchesHost(name string, patterns []string) bool {
	matched := false
	for _, pattern := range patterns {
		negated := strings.HasPrefix(pattern, "!")
		if matchesHostPattern(name, strings.TrimPrefix(pattern, "!")) {
			if negated {
				return false
			}
			matched = true
		}
	}
	return matched
}

// OpenSSH Host uses * and ? wildcards but treats square brackets literally.
func matchesHostPattern(name, pattern string) bool {
	star, retry := -1, 0
	i, j := 0, 0
	for i < len(name) {
		switch {
		case j < len(pattern) && pattern[j] == '*':
			star, retry = j, i
			j++
		case j < len(pattern) && (pattern[j] == '?' || pattern[j] == name[i]):
			i++
			j++
		case star >= 0:
			retry++
			i, j = retry, star+1
		default:
			return false
		}
	}
	return strings.Trim(pattern[j:], "*") == ""
}
