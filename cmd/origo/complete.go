package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/scaffold"
	"github.com/go-origo/origo/internal/term"
)

const completionUsage = `usage: origo completion bash|zsh|fish|powershell

completion prints the script that lets the shell complete origo's commands,
their flags and the values of those flags. Load it from the shell's startup
file:

  bash        eval "$(origo completion bash)"             in ~/.bashrc
  zsh         source <(origo completion zsh)              in ~/.zshrc, after compinit
  fish        origo completion fish | source              in ~/.config/fish/config.fish
  powershell  origo completion powershell | Out-String | Invoke-Expression
              in $PROFILE

Each completion runs "origo __complete" with the words typed so far: it never
builds nor runs the app. The app's own commands and their flags complete from
the last manifest origo saw, which origo dev refreshes after every build (as do
check --app, client:ts, diff and event:list --dispatches); before that they complete files.
`

//go:embed completions
var completionScripts embed.FS

// shells are the shells completion writes a script for.
var shells = []string{"bash", "zsh", "fish", "powershell"}

func completionCmd(args []string, e env) int {
	if len(args) == 1 && args[0] != "-h" && args[0] != "-help" && args[0] != "--help" {
		if !slices.Contains(shells, args[0]) {
			return fail(e, "completion %s: the shell is one of %s", args[0], strings.Join(shells, ", "))
		}
		script, err := completionScripts.ReadFile("completions/origo." + args[0])
		if err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo completion: %v\n", err)
			return 1
		}
		_, _ = e.stdout.Write(script)
		return 0
	}
	writeUsage(e.stderr, completionUsage, nil)
	if len(args) == 0 || len(args) > 1 {
		return 2
	}
	return 0
}

// A completion is what "origo __complete" prints: one candidate a line, its
// description after a tab, and a last line that tells the shell what else to do.
type completion struct {
	candidates []candidate
	directive  string
}

type candidate struct{ value, desc string }

// The directives of the last line.
const (
	// directiveSpace adds nothing to the candidates, after which the shell
	// leaves a space.
	directiveSpace = ":space"
	// directiveNoSpace leaves the cursor after the candidate, for a value to go on.
	directiveNoSpace = ":nospace"
	// directiveDirs adds the directories.
	directiveDirs = ":dirs"
	// directiveFiles adds the files; ":files json" only those ending in .json.
	directiveFiles = ":files"
)

// completeCmd prints the completion of args, the words after "origo" whose last
// is the one being typed, possibly empty.
func completeCmd(ctx context.Context, dir, pkg string, args []string, e env) int {
	if len(args) == 0 {
		args = []string{""}
	}
	c := complete(ctx, dir, pkg, args[:len(args)-1], args[len(args)-1], e)
	var b strings.Builder
	for _, cand := range c.candidates {
		if !strings.HasPrefix(cand.value, args[len(args)-1]) || strings.ContainsAny(cand.value, "\t\n") {
			continue
		}
		b.WriteString(cand.value)
		if cand.desc != "" {
			b.WriteString("\t" + strings.ReplaceAll(term.Sanitize(cand.desc), "\t", " "))
		}
		b.WriteByte('\n')
	}
	b.WriteString(c.directive + "\n")
	_, _ = io.WriteString(e.stdout, b.String())
	return 0
}

func complete(ctx context.Context, dir, pkg string, words []string, cur string, e env) completion {
	// origo's own flags come before the command.
	i := 0
	for ; i < len(words) && strings.HasPrefix(words[i], "-"); i++ {
		switch flagName, value, hasValue := strings.Cut(words[i], "="); flagName {
		case "--":
			// The words after -- are the app's.
			return appCompletion(loadManifest(dir, pkg, e), words[i+1:], cur, nil)
		case "-C", "--C", "-p", "--p":
			if !hasValue && i+1 < len(words) {
				i++
				value = words[i]
			}
			if strings.TrimLeft(flagName, "-") == "C" {
				dir = value
			} else {
				pkg = value
			}
		}
	}
	if i == len(words) {
		if prev := last(words); prev == "-C" || prev == "--C" || prev == "-p" || prev == "--p" {
			return completion{directive: directiveDirs}
		}
		if strings.HasPrefix(cur, "-") {
			return completion{directive: directiveSpace, candidates: []candidate{
				{"-C", "run in dir, as go -C does"},
				{"-p", "the app's main package"},
				{"--", "end of origo's flags"},
				{"--help", "show the help"},
			}}
		}
		own := commandCandidates()
		app := appCompletion(loadManifest(dir, pkg, e), nil, cur, own)
		return completion{directive: directiveSpace, candidates: append(own, app.candidates...)}
	}
	cmd, rest := words[i], words[i+1:]
	if slices.Contains(rest, "--") {
		return completion{directive: directiveFiles}
	}
	if cmd == "completion" {
		if len(rest) > 0 {
			return completion{directive: directiveSpace}
		}
		var c []candidate
		for _, sh := range shells {
			c = append(c, candidate{value: sh})
		}
		return completion{directive: directiveSpace, candidates: c}
	}
	fs := commandFlags(ctx, cmd)
	if fs == nil {
		// The app's command, as the last manifest origo saw describes it.
		return appCompletion(loadManifest(dir, pkg, e), words[i:], cur, nil)
	}
	if name, value, ok := strings.Cut(cur, "="); ok && strings.HasPrefix(cur, "-") {
		if f := fs.Lookup(strings.TrimLeft(name, "-")); f != nil {
			return flagValues(cmd, f, name+"=", value)
		}
		return completion{directive: directiveSpace}
	}
	if prev := last(rest); strings.HasPrefix(prev, "-") && !strings.Contains(prev, "=") {
		if f := fs.Lookup(strings.TrimLeft(prev, "-")); f != nil && !isBool(f) {
			return flagValues(cmd, f, "", cur)
		}
	}
	if strings.HasPrefix(cur, "-") {
		var c []candidate
		fs.VisitAll(func(f *flag.Flag) {
			_, use := flag.UnquoteUsage(f)
			c = append(c, candidate{flagName(f.Name), use})
		})
		return completion{directive: directiveSpace, candidates: c}
	}
	return positional(dir, cmd, cur)
}

// commandFlags returns the flags of one of origo's commands, as the command
// defines them, or nil for a command of the app.
func commandFlags(ctx context.Context, cmd string) *flag.FlagSet {
	var fs *flag.FlagSet
	e := env{stdout: io.Discard, stderr: io.Discard, probe: func(set *flag.FlagSet) { fs = set }}
	switch {
	case ownCommands[cmd] != nil:
		ownCommands[cmd](ctx, ".", ".", nil, e)
	case cmd == "event:list":
		_, _ = eventsCmd(ctx, ".", ".", []string{"--dispatches"}, e)
	case cmd == "openapi:dump":
		// The app's own command, to which origo adds --ts.
		fs = flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.String("o", "", "write the document to this `file`")
		fs.String("ts", "", "also write its TypeScript types to this `file`, through openapi-typescript")
	}
	return fs
}

// flagValues completes the value of flag f, after prefix ("--with=" or "").
func flagValues(cmd string, f *flag.Flag, prefix, value string) completion {
	var choices []string
	switch {
	case f.Name == "with" && cmd == "new":
		choices = scaffold.Channels
	case f.Name == "with" && cmd == "make:command":
		choices = scaffold.CommandChannels
	case f.Name == "with" && cmd == "make:resource":
		choices = scaffold.ResourceParts
	case f.Name == "channels" && cmd == "make:resource":
		choices = scaffold.ResourceChannels
	case f.Name == "channels" && cmd == "make:test":
		choices = scaffold.TestChannels
	case prefix != "":
		// Paths after "--flag=" are the program's to complete: the shells
		// complete only whole words.
		return completion{directive: directiveSpace}
	case f.Name == "dir" || strings.HasSuffix(f.Name, "-dir") || f.Name == "replace":
		return completion{directive: directiveDirs}
	case f.Name == "against":
		return completion{directive: directiveFiles + " json"}
	case f.Name == "env-file" || f.Name == "ts" || f.Name == "o" || f.Name == "client":
		return completion{directive: directiveFiles}
	default:
		return completion{directive: directiveSpace}
	}
	// A comma-separated list: complete its last item.
	done, part := "", value
	if i := strings.LastIndexByte(value, ','); i >= 0 {
		done, part = value[:i+1], value[i+1:]
	}
	chosen := strings.Split(done, ",")
	var c []candidate
	for _, choice := range choices {
		if strings.HasPrefix(choice, part) && !slices.Contains(chosen, choice) {
			c = append(c, candidate{value: prefix + done + choice})
		}
	}
	return completion{directive: directiveNoSpace, candidates: c}
}

// positional completes the arguments of origo's commands.
func positional(dir, cmd, cur string) completion {
	switch cmd {
	case "new", "make:module":
		return completion{directive: directiveDirs}
	case "make:command", "make:event", "make:middleware", "make:job", "make:test":
		return completion{directive: directiveNoSpace, candidates: packageDirs(dir, cur)}
	case "diff":
		return completion{directive: directiveFiles + " json"}
	case "add":
		var c []candidate
		for _, f := range scaffold.Features {
			if strings.HasPrefix(f, cur) {
				c = append(c, candidate{value: f})
			}
		}
		return completion{directive: directiveSpace, candidates: c}
	case "check", "model:show", "event:list":
		return completion{directive: directiveDirs, candidates: []candidate{{"./...", "every package of the module"}}}
	}
	return completion{directive: directiveSpace}
}

// packageDirs completes the <package dir> of a <package dir>.<Name> reference:
// the directories of the module at the level being typed, as "dir/" to go
// deeper and, when they hold Go files, as "dir." for the name to follow.
func packageDirs(dir, cur string) []candidate {
	m, err := scaffold.FindModule(dir)
	if err != nil || strings.Contains(cur, ".") {
		return nil
	}
	parent := ""
	if i := strings.LastIndexByte(cur, '/'); i >= 0 {
		parent = cur[:i+1]
	}
	entries, err := os.ReadDir(filepath.Join(m.Root, filepath.FromSlash(parent)))
	if err != nil {
		return nil
	}
	var c []candidate
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || skippedDir(name) {
			continue
		}
		path := filepath.Join(m.Root, filepath.FromSlash(parent), name)
		goFiles, _ := filepath.Glob(filepath.Join(path, "*.go"))
		if len(goFiles) > 0 {
			c = append(c, candidate{parent + name + ".", "package " + name})
		}
		if hasSubdir(path) {
			c = append(c, candidate{value: parent + name + "/"})
		}
	}
	return c
}

func hasSubdir(path string) bool {
	entries, _ := os.ReadDir(path)
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.IsDir() && !skippedDir(e.Name()) })
}

// skippedDir reports the directories that hold no package of the app, as
// origo dev skips them.
func skippedDir(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
		name == "testdata" || name == "vendor" || name == "node_modules"
}

// commandCandidates lists the commands of the help, with their summaries.
func commandCandidates() []candidate {
	var c []candidate
	lines := strings.Split(usage, "\n")
	for i, line := range lines {
		entry, ok := strings.CutPrefix(line, "  ")
		if !ok || entry == "" || entry[0] == ' ' || entry[0] == '-' {
			continue
		}
		name, desc, _ := strings.Cut(entry, " ")
		desc = strings.TrimSpace(desc)
		if desc == "" && i+1 < len(lines) {
			desc = strings.TrimSpace(lines[i+1])
		}
		c = append(c, candidate{name, desc})
	}
	return c
}

func flagName(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

func isBool(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

func last(words []string) string {
	if len(words) == 0 {
		return ""
	}
	return words[len(words)-1]
}

// appCommand is a command of the app's CLI channel, from its manifest.
type appCommand struct {
	words   []string
	summary string
	flags   []candidate
}

func appCommands(m *manifest.Manifest) []appCommand {
	var cmds []appCommand
	for _, c := range m.Commands {
		b, ok := c.Bindings["cli"]
		words := strings.Fields(b.Address)
		if !ok || len(words) == 0 {
			continue
		}
		cmd := appCommand{words: words, summary: c.Summary}
		if in := c.Inputs["cli"]; in != nil {
			if in.Schema != nil {
				for _, name := range slices.Sorted(maps.Keys(in.Schema.Properties)) {
					desc := in.Schema.Properties[name].Description
					if slices.Contains(in.Schema.Required, name) {
						desc = strings.TrimSpace("(required) " + desc)
					}
					cmd.flags = append(cmd.flags, candidate{"--" + name, desc})
				}
			}
			for _, o := range in.Outside {
				cmd.flags = append(cmd.flags, candidate{value: "--" + o.Name})
			}
		}
		cmd.flags = append(cmd.flags, candidate{"--help", "show the command's help"})
		cmds = append(cmds, cmd)
	}
	return cmds
}

// appCompletion completes words, the app's command typed so far, from its
// manifest m: the next word of a command, or the flags of the command they name.
// Candidates that skip already offers are left out. Without a manifest, as
// before origo has seen one, it completes files.
func appCompletion(m *manifest.Manifest, words []string, cur string, skip []candidate) completion {
	if m == nil {
		return completion{directive: directiveFiles}
	}
	var next []candidate
	var named *appCommand
	cmds := appCommands(m)
	for i := range cmds {
		c := &cmds[i]
		switch {
		case len(words) < len(c.words) && slices.Equal(words, c.words[:len(words)]):
			word := c.words[len(words)]
			desc := "commands of the app"
			if len(c.words) == len(words)+1 {
				desc = c.summary
			}
			if !slices.ContainsFunc(next, func(n candidate) bool { return n.value == word }) &&
				!slices.ContainsFunc(skip, func(n candidate) bool { return n.value == word }) {
				next = append(next, candidate{word, desc})
			}
		case len(words) >= len(c.words) && slices.Equal(words[:len(c.words)], c.words):
			if named == nil || len(c.words) > len(named.words) {
				named = c
			}
		}
	}
	if named != nil && strings.HasPrefix(cur, "-") {
		return completion{directive: directiveSpace, candidates: named.flags}
	}
	if len(next) > 0 && (named == nil || len(words) == len(named.words)) {
		return completion{directive: directiveSpace, candidates: next}
	}
	return completion{directive: directiveFiles}
}
