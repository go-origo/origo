package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

func parseFlagToken(arg string) (name, value string, hasValue, isFlag bool) {
	if after, ok := strings.CutPrefix(arg, "--"); ok {
		if after == "" {
			return "", "", false, false
		}
		name, value, hasValue = strings.Cut(after, "=")
		return name, value, hasValue, true
	}
	if after, ok := strings.CutPrefix(arg, "-"); ok && after != "" {
		// Negative numbers and durations ("-5", "-.5", "-1h") stay values; "-x..." is a flag,
		// so a typo like "-titel" fails as an unknown flag instead of becoming a value.
		if after[0] >= '0' && after[0] <= '9' || after[0] == '.' {
			return "", "", false, false
		}
		name, value, hasValue = strings.Cut(after, "=")
		return name, value, hasValue, true
	}
	return "", "", false, false
}

func (c *CommandLine) withPrefix(prefix []string) []*command {
	return slices.DeleteFunc(slices.Clone(c.cmds), func(x *command) bool {
		return len(x.words) < len(prefix) || !slices.Equal(x.words[:len(prefix)], prefix)
	})
}

func (cmd *command) helpAt(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return -1
		case isHelp(arg):
			return i
		}
		name, _, has, isFlag := parseFlagToken(arg)
		if !isFlag || has {
			continue
		}
		if f := cmd.lookup(name); f != nil && !f.isBool {
			i++
		}
	}
	return -1
}

func (cmd *command) lookup(name string) *flag {
	for i := range cmd.flags {
		if cmd.flags[i].name == name {
			return &cmd.flags[i]
		}
	}
	return nil
}

// nearestFlag returns the flag a typo most likely meant, or "".
func (cmd *command) nearestFlag(name string) string {
	name = strings.ToLower(name)
	best, bestDist := "", -1
	for _, f := range cmd.flags {
		d := editDistance(name, strings.ToLower(f.name))
		if withinEditBudget(name, f.name, d) && (bestDist < 0 || d < bestDist) {
			best, bestDist = f.name, d
		}
	}
	return best
}

func (cmd *command) usage() string {
	words, parts := cmd.helpParts(false)
	return formatUsageLine(words, parts, false, resolvedTheme{})
}

func (c *CommandLine) find(args []string) (found *command, rest []string) {
	for _, cmd := range c.cmds {
		n := len(cmd.words)
		if n <= len(args) && slices.Equal(cmd.words, args[:n]) && (found == nil || n > len(found.words)) {
			found, rest = cmd, args[n:]
		}
	}
	return found, rest
}

func (cmd *command) invalid(format string, a ...any) error {
	msg := fmt.Sprintf(format, a...) + "\nusage: " + cmd.usage()
	return core.ChannelError(channel.Key{}, core.CategoryInvalid, "invalid_args", msg)
}

func (cmd *command) parse(args []string) (normal map[string]channel.Raw, outside map[string][]string, yesVal, yesProvided bool, err error) {
	values := map[string][]string{}
	var plain []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			plain = append(plain, args...)
			break
		}
		name, value, has, isFlag := parseFlagToken(arg)
		if !isFlag {
			plain = append(plain, arg)
			continue
		}
		f := cmd.lookup(name)
		switch {
		case f == nil:
			msg := "unknown flag --" + term.Sanitize(name)
			if near := cmd.nearestFlag(name); near != "" {
				msg += " (did you mean --" + near + "?)"
			}
			return nil, nil, false, false, cmd.invalid("%s", msg)
		case has:
		case f.isBool:
			value = "true"
		case len(args) == 0:
			return nil, nil, false, false, cmd.invalid("--%s needs a value", name)
		default:
			value, args = args[0], args[1:]
		}
		if _, dup := values[name]; dup && (!f.isSlice || !f.Textual()) {
			return nil, nil, false, false, cmd.invalid("--%s specified more than once", name)
		}
		values[name] = append(values[name], value)
	}
	normal, outside = map[string]channel.Raw{}, map[string][]string{}
	for _, f := range cmd.flags {
		v := values[f.name]
		if v == nil && !f.outside && len(plain) > 0 {
			v, plain = plain[:1:1], plain[1:]
		}
		switch {
		case v == nil:
		case cmd.needsConfirm && f.name == "yes":
			var parseErr error
			yesVal, parseErr = strconv.ParseBool(v[0])
			if parseErr != nil {
				return nil, nil, false, false, cmd.invalid("--yes must be true or false")
			}
			yesProvided = true
		case f.outside:
			outside[f.name] = v
		case f.Textual():
			normal[f.Name] = channel.Raw{Text: v}
		default:
			normal[f.Name] = channel.Raw{JSON: []byte(v[0])}
		}
	}
	if len(plain) > 0 {
		return nil, nil, false, false, cmd.invalid("unexpected argument %q", plain[0])
	}
	return normal, outside, yesVal, yesProvided, nil
}
