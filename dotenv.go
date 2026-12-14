package origo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const maxDotEnvBytes = 1 << 20 // 1 MiB

// loadDotEnv reads and parses a .env file following the godotenv format.
func loadDotEnv(path string, allowMissing bool) (map[string]string, error) {
	f, err := os.Open(path) //nolint:gosec // path is an explicit application .env file
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("origo: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxDotEnvBytes+1))
	if err != nil {
		return nil, fmt.Errorf("origo: read %s: %w", path, err)
	}
	if len(data) > maxDotEnvBytes {
		return nil, fmt.Errorf("origo: %s exceeds %d bytes", path, maxDotEnvBytes)
	}
	return parseDotEnv(path, data, os.LookupEnv)
}

// dotEnvSyntaxError locates a syntax error of a .env file. Its message can quote the
// file's text, so env:check reports only Source and Line.
type dotEnvSyntaxError struct {
	Source string
	Line   int
	Err    error
}

func (e *dotEnvSyntaxError) Error() string {
	return fmt.Sprintf("origo: %s:%d: %v", e.Source, e.Line, e.Err)
}

func (e *dotEnvSyntaxError) Unwrap() error { return e.Err }

// parseDotEnv parses a .env payload following the godotenv format:
//   - Blank lines and # comment lines are ignored; UTF-8 BOM and CRLF/CR are normalized.
//   - Optional "export" prefix followed by horizontal whitespace.
//   - Keys match [A-Za-z0-9_.-] (non-empty) separated from values by '=' or ':'.
//   - Single-quoted values preserve text verbatim across lines with no escape or variable expansion.
//   - Double-quoted values span lines, expand \n, \r, \$, \\, \" (and other \x -> x), and expand $VAR / ${VAR}.
//   - Unquoted values trim leading/trailing horizontal whitespace, strip inline # comments
//     preceded by horizontal whitespace (including "FOO= # comment" -> ""), and expand $VAR / ${VAR}.
//   - Variable expansion looks up previously parsed keys first, then lookup (process env), else "".
//   - Syntax errors (NUL bytes, missing separator, empty or invalid key, unterminated quotes,
//     unexpected non-comment text after a closing quote) fail closed with source:line diagnostics.
func parseDotEnv(source string, data []byte, lookup func(string) (string, bool)) (map[string]string, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("origo: %s: contains NUL byte", source)
	}
	src := strings.TrimPrefix(string(data), "\uFEFF")
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")

	out := make(map[string]string)
	pos := 0
	line := 1

	for pos < len(src) {
		pos, line = skipIgnorable(src, pos, line)
		if pos >= len(src) {
			break
		}

		stmtLine := line
		key, nextPos, err := parseDotEnvKey(src, pos)
		if err != nil {
			return nil, &dotEnvSyntaxError{source, stmtLine, err}
		}

		val, nextPos, nextLine, err := parseDotEnvVal(src, nextPos, stmtLine, out, lookup)
		if err != nil {
			return nil, &dotEnvSyntaxError{source, stmtLine, err}
		}

		out[key] = val
		pos = nextPos
		line = nextLine
	}

	return out, nil
}

func skipIgnorable(src string, pos, line int) (int, int) {
	for pos < len(src) {
		c := src[pos]
		if c == '\n' {
			line++
			pos++
			continue
		}
		if isHspace(c) {
			pos++
			continue
		}
		if c == '#' {
			for pos < len(src) && src[pos] != '\n' {
				pos++
			}
			continue
		}
		return pos, line
	}
	return pos, line
}

func parseDotEnvKey(src string, pos int) (key string, afterSep int, err error) {
	if strings.HasPrefix(src[pos:], "export") && pos+len("export") < len(src) && isHspace(src[pos+len("export")]) {
		pos += len("export")
		for pos < len(src) && isHspace(src[pos]) {
			pos++
		}
	}

	keyStart := pos
	keyEnd := pos
	seenSpace := false

	for pos < len(src) {
		c := src[pos]
		if c == '\n' {
			return "", pos, errors.New("missing '=' or ':'")
		}
		if c == '=' || c == ':' {
			key = src[keyStart:keyEnd]
			if key == "" {
				return "", pos, fmt.Errorf("invalid variable name %q", key)
			}
			return key, pos + 1, nil
		}
		if isHspace(c) {
			seenSpace = true
			pos++
			continue
		}
		if seenSpace {
			return "", pos, fmt.Errorf("unexpected character %q in variable name", c)
		}
		if !isDotEnvKeyChar(c) {
			return "", pos, fmt.Errorf("invalid character %q in variable name", c)
		}
		pos++
		keyEnd = pos
	}

	return "", pos, errors.New("missing '=' or ':'")
}

func parseDotEnvVal(
	src string,
	pos, line int,
	vars map[string]string,
	lookup func(string) (string, bool),
) (val string, nextPos, nextLine int, err error) {
	valStart := pos
	for pos < len(src) && isHspace(src[pos]) {
		pos++
	}
	hadSpace := pos > valStart

	if pos >= len(src) {
		return "", pos, line, nil
	}
	if src[pos] == '\n' {
		return "", pos + 1, line + 1, nil
	}
	// Whitespace immediately followed by '#' starts an inline comment (e.g. "FOO= # comment" -> "").
	if src[pos] == '#' && hadSpace {
		pos, line = skipToNextLine(src, pos, line)
		return "", pos, line, nil
	}

	switch src[pos] {
	case '\'':
		return parseSingleQuotedVal(src, pos+1, line)
	case '"':
		return parseDoubleQuotedVal(src, pos+1, line, vars, lookup)
	default:
		return parseUnquotedVal(src, pos, line, vars, lookup)
	}
}

func parseSingleQuotedVal(src string, pos, line int) (string, int, int, error) {
	start := pos
	for pos < len(src) {
		if src[pos] == '\n' {
			line++
			pos++
			continue
		}
		if src[pos] == '\'' && !isEscaped(src, start, pos) {
			val := src[start:pos]
			nextPos, nextLine, err := consumeQuoteTail(src, pos+1, line)
			if err != nil {
				return "", nextPos, nextLine, err
			}
			return val, nextPos, nextLine, nil
		}
		pos++
	}
	return "", pos, line, errors.New("unterminated single quote")
}

func parseDoubleQuotedVal(
	src string,
	pos, line int,
	vars map[string]string,
	lookup func(string) (string, bool),
) (string, int, int, error) {
	start := pos
	for pos < len(src) {
		if src[pos] == '\n' {
			line++
			pos++
			continue
		}
		if src[pos] == '"' && !isEscaped(src, start, pos) {
			inner := src[start:pos]
			nextPos, nextLine, err := consumeQuoteTail(src, pos+1, line)
			if err != nil {
				return "", nextPos, nextLine, err
			}
			return expandDoubleQuoted(inner, vars, lookup), nextPos, nextLine, nil
		}
		pos++
	}
	return "", pos, line, errors.New("unterminated double quote")
}

func consumeQuoteTail(src string, pos, line int) (int, int, error) {
	for pos < len(src) && isHspace(src[pos]) {
		pos++
	}
	if pos >= len(src) {
		return pos, line, nil
	}
	if src[pos] == '\n' {
		return pos + 1, line + 1, nil
	}
	if src[pos] == '#' {
		pos, line = skipToNextLine(src, pos, line)
		return pos, line, nil
	}
	end := pos
	for end < len(src) && src[end] != '\n' {
		end++
	}
	return pos, line, fmt.Errorf("unexpected trailing text %q after closing quote", strings.TrimRightFunc(src[pos:end], isHspaceRune))
}

func parseUnquotedVal(
	src string,
	pos, line int,
	vars map[string]string,
	lookup func(string) (string, bool),
) (string, int, int, error) {
	eol := pos
	for eol < len(src) && src[eol] != '\n' {
		eol++
	}
	raw := src[pos:eol]

	// Strip an inline "# comment" only when preceded by horizontal whitespace,
	// so values like "foo#baz" or "#38bdf8" stay intact.
	for i := 1; i < len(raw); i++ {
		if raw[i] == '#' && isHspace(raw[i-1]) {
			raw = raw[:i]
			break
		}
	}
	raw = strings.TrimRightFunc(raw, isHspaceRune)

	nextPos := eol
	nextLine := line
	if eol < len(src) && src[eol] == '\n' {
		nextPos = eol + 1
		nextLine = line + 1
	}
	return expandUnquoted(raw, vars, lookup), nextPos, nextLine, nil
}

func expandDoubleQuoted(s string, vars map[string]string, lookup func(string) (string, bool)) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				b.WriteByte('\\')
				i++
				continue
			}
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			default:
				b.WriteByte(s[i+1])
			}
			i += 2
		case '$':
			expanded, consumed := expandVarAt(s[i:], vars, lookup)
			b.WriteString(expanded)
			i += consumed
		default:
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

func expandUnquoted(s string, vars map[string]string, lookup func(string) (string, bool)) string {
	if strings.IndexByte(s, '$') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		if s[i] == '$' {
			expanded, consumed := expandVarAt(s[i:], vars, lookup)
			b.WriteString(expanded)
			i += consumed
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func expandVarAt(s string, vars map[string]string, lookup func(string) (string, bool)) (string, int) {
	if len(s) < 2 {
		return "$", 1
	}
	// Never treat $(...) as a variable reference.
	if s[1] == '(' {
		return "$", 1
	}
	if s[1] == '{' {
		j := 2
		for j < len(s) && isExpandVarChar(s[j]) {
			j++
		}
		if j > 2 && j < len(s) && s[j] == '}' {
			return resolveVar(s[2:j], vars, lookup), j + 1
		}
		return "$", 1
	}
	j := 1
	for j < len(s) && isExpandVarChar(s[j]) {
		j++
	}
	if j > 1 {
		return resolveVar(s[1:j], vars, lookup), j
	}
	return "$", 1
}

func resolveVar(name string, vars map[string]string, lookup func(string) (string, bool)) string {
	if v, ok := vars[name]; ok {
		return v
	}
	if lookup != nil {
		if v, ok := lookup(name); ok {
			return v
		}
	}
	return ""
}

func isEscaped(src string, start, pos int) bool {
	backslashes := 0
	for j := pos - 1; j >= start && src[j] == '\\'; j-- {
		backslashes++
	}
	return backslashes%2 == 1
}

func skipToNextLine(src string, pos, line int) (int, int) {
	for pos < len(src) && src[pos] != '\n' {
		pos++
	}
	if pos < len(src) && src[pos] == '\n' {
		return pos + 1, line + 1
	}
	return pos, line
}

func isHspace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\v' || c == '\f'
}

func isHspaceRune(r rune) bool {
	return r == ' ' || r == '\t' || r == '\v' || r == '\f'
}

func isDotEnvKeyChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '_' || c == '.' || c == '-'
}

func isExpandVarChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}
