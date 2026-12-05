package cli

import "github.com/gowuwu/gowuwu/internal/term"

// Color specifies a terminal color using hex ("#RRGGBB" or "#RGB"), an ANSI 256
// palette index ("0" to "255"), or a raw SGR escape sequence.
type Color string

// LightDarkFunc selects a light- or dark-background color based on the active terminal.
type LightDarkFunc func(light, dark Color) Color

// ColorScheme configures the colors used to render CLI help, flags, and prompts.
// SuggestHead and SuggestCmd are kept for compatibility: "Did you mean" suggestions are
// part of the returned error, whose message is always plain text.
type ColorScheme struct {
	Title       Color
	Subtitle    Color
	Command     Color
	Flag        Color
	FlagType    Color
	Required    Color
	Muted       Color
	Border      Color
	SuggestHead Color
	SuggestCmd  Color
}

// DefaultColorScheme returns the built-in adaptive color scheme inspired by Charmbracelet Fang.
// When ld is nil, dark-background colors are selected.
func DefaultColorScheme(ld LightDarkFunc) ColorScheme {
	if ld == nil {
		ld = func(_, dark Color) Color { return dark }
	}
	return ColorScheme{
		Title:       ld("57", "99"),
		Subtitle:    ld("30", "86"),
		Command:     ld("57", "99"),
		Flag:        ld("30", "86"),
		FlagType:    ld("130", "214"),
		Required:    ld("162", "205"),
		Muted:       ld("241", "245"),
		Border:      ld("248", "240"),
		SuggestHead: ld("130", "214"),
		SuggestCmd:  ld("30", "86"),
	}
}

type resolvedTheme struct {
	title       string
	subtitle    string
	command     string
	flag        string
	flagType    string
	required    string
	muted       string
	border      string
	suggestHead string
	suggestCmd  string
}

func resolveTheme(cfg Config) resolvedTheme {
	isDark := term.IsDarkBackground()
	ld := func(light, dark Color) Color {
		if isDark {
			return dark
		}
		return light
	}
	cs := DefaultColorScheme(ld)
	if cfg.ColorScheme != nil {
		mergeColorScheme(&cs, cfg.ColorScheme(ld))
	}
	return resolvedTheme{
		title:       term.ColorCode(string(cs.Title)),
		subtitle:    term.ColorCode(string(cs.Subtitle)),
		command:     term.ColorCode(string(cs.Command)),
		flag:        term.ColorCode(string(cs.Flag)),
		flagType:    term.ColorCode(string(cs.FlagType)),
		required:    term.ColorCode(string(cs.Required)),
		muted:       term.ColorCode(string(cs.Muted)),
		border:      term.ColorCode(string(cs.Border)),
		suggestHead: term.ColorCode(string(cs.SuggestHead)),
		suggestCmd:  term.ColorCode(string(cs.SuggestCmd)),
	}
}

func mergeColorScheme(dst *ColorScheme, src ColorScheme) {
	if src.Title != "" {
		dst.Title = src.Title
	}
	if src.Subtitle != "" {
		dst.Subtitle = src.Subtitle
	}
	if src.Command != "" {
		dst.Command = src.Command
	}
	if src.Flag != "" {
		dst.Flag = src.Flag
	}
	if src.FlagType != "" {
		dst.FlagType = src.FlagType
	}
	if src.Required != "" {
		dst.Required = src.Required
	}
	if src.Muted != "" {
		dst.Muted = src.Muted
	}
	if src.Border != "" {
		dst.Border = src.Border
	}
	if src.SuggestHead != "" {
		dst.SuggestHead = src.SuggestHead
	}
	if src.SuggestCmd != "" {
		dst.SuggestCmd = src.SuggestCmd
	}
}
