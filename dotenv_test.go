package origo

import (
	"maps"
	"strings"
	"testing"
)

func parseDotEnvTest(t *testing.T, input string, lookup func(string) (string, bool)) map[string]string {
	t.Helper()
	got, err := parseDotEnv(".env", []byte(input), lookup)
	if err != nil {
		t.Fatalf("parseDotEnv(%q) unexpected error: %v", input, err)
	}
	return got
}

func assertDotEnvEqual(t *testing.T, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("got:\n  %#v\nwant:\n  %#v", got, want)
	}
}

// Ported from joho/godotenv fixtures: plain.env, quoted.env, exported.env,
// equals.env, comments.env, substitutions.env, hyphen.env, invalid1.env.
func TestDotEnvGodotenvFixtures(t *testing.T) {
	t.Run("plain.env", func(t *testing.T) {
		src := "" +
			"OPTION_A=1\n" +
			"OPTION_B=2\n" +
			"OPTION_C= 3\n" +
			"OPTION_D =4\n" +
			"OPTION_E = 5\n" +
			"OPTION_F = \n" +
			"OPTION_G=\n" +
			"OPTION_H=1 2"
		got := parseDotEnvTest(t, src, nil)
		assertDotEnvEqual(t, got, map[string]string{
			"OPTION_A": "1",
			"OPTION_B": "2",
			"OPTION_C": "3",
			"OPTION_D": "4",
			"OPTION_E": "5",
			"OPTION_F": "",
			"OPTION_G": "",
			"OPTION_H": "1 2",
		})
	})

	t.Run("quoted.env", func(t *testing.T) {
		src := "" +
			"OPTION_A='1'\n" +
			"OPTION_B='2'\n" +
			"OPTION_C=''\n" +
			"OPTION_D='\\n'\n" +
			"OPTION_E=\"1\"\n" +
			"OPTION_F=\"2\"\n" +
			"OPTION_G=\"\"\n" +
			"OPTION_H=\"\\n\"\n" +
			"OPTION_I = \"echo 'asd'\"\n" +
			"OPTION_J='line 1\n" +
			"line 2'\n" +
			"OPTION_K='line one\n" +
			"this is \\'quoted\\'\n" +
			"one more line'\n" +
			"OPTION_L=\"line 1\n" +
			"line 2\"\n" +
			"OPTION_M=\"line one\n" +
			"this is \\\"quoted\\\"\n" +
			"one more line\"\n"
		got := parseDotEnvTest(t, src, nil)
		assertDotEnvEqual(t, got, map[string]string{
			"OPTION_A": "1",
			"OPTION_B": "2",
			"OPTION_C": "",
			"OPTION_D": `\n`,
			"OPTION_E": "1",
			"OPTION_F": "2",
			"OPTION_G": "",
			"OPTION_H": "\n",
			"OPTION_I": "echo 'asd'",
			"OPTION_J": "line 1\nline 2",
			"OPTION_K": "line one\nthis is \\'quoted\\'\none more line",
			"OPTION_L": "line 1\nline 2",
			"OPTION_M": "line one\nthis is \"quoted\"\none more line",
		})
	})

	t.Run("exported.env", func(t *testing.T) {
		src := "export OPTION_A=2\nexport OPTION_B='\\n'\n"
		got := parseDotEnvTest(t, src, nil)
		assertDotEnvEqual(t, got, map[string]string{
			"OPTION_A": "2",
			"OPTION_B": `\n`,
		})
	})

	t.Run("equals.env", func(t *testing.T) {
		src := "export OPTION_A='postgres://localhost:5432/database?sslmode=disable'\n"
		got := parseDotEnvTest(t, src, nil)
		assertDotEnvEqual(t, got, map[string]string{
			"OPTION_A": "postgres://localhost:5432/database?sslmode=disable",
		})
	})

	t.Run("hyphen.env", func(t *testing.T) {
		src := "OPTION_A=abc\nOPTION-B=def\n"
		got := parseDotEnvTest(t, src, nil)
		assertDotEnvEqual(t, got, map[string]string{
			"OPTION_A": "abc",
			"OPTION-B": "def",
		})
	})

	t.Run("comments.env", func(t *testing.T) {
		src := "" +
			"# Full line comment\n" +
			"qux=thud # fred # other\n" +
			"thud=fred#qux # other\n" +
			"fred=qux#baz # other # more\n" +
			"foo=bar # baz\n" +
			"bar=foo#baz\n" +
			"baz=\"foo\"#bar\n"
		got := parseDotEnvTest(t, src, nil)
		assertDotEnvEqual(t, got, map[string]string{
			"qux":  "thud",
			"thud": "fred#qux",
			"fred": "qux#baz",
			"foo":  "bar",
			"bar":  "foo#baz",
			"baz":  "foo",
		})
	})

	t.Run("substitutions.env", func(t *testing.T) {
		src := "" +
			"OPTION_A=1\n" +
			"OPTION_B=${OPTION_A}\n" +
			"OPTION_C=$OPTION_B\n" +
			"OPTION_D=${OPTION_A}${OPTION_B}\n" +
			"OPTION_E=${OPTION_NOT_DEFINED}\n" +
			"OPTION_F=${GLOBAL_OPTION}\n"
		lookup := func(k string) (string, bool) {
			if k == "GLOBAL_OPTION" {
				return "global", true
			}
			return "", false
		}
		got := parseDotEnvTest(t, src, lookup)
		assertDotEnvEqual(t, got, map[string]string{
			"OPTION_A": "1",
			"OPTION_B": "1",
			"OPTION_C": "1",
			"OPTION_D": "11",
			"OPTION_E": "",
			"OPTION_F": "global",
		})
	})

	t.Run("invalid1.env", func(t *testing.T) {
		if _, err := parseDotEnv(".env", []byte("INVALID LINE\nfoo=bar\n"), nil); err == nil {
			t.Fatal("expected error for invalid1.env")
		}
	})
}

func TestDotEnvGodotenvParsingCases(t *testing.T) {
	cases := []struct {
		name  string
		input string
		key   string
		want  string
	}{
		{"unquoted", "FOO=bar", "FOO", "bar"},
		{"space before eq", "FOO =bar", "FOO", "bar"},
		{"space after eq", "FOO= bar", "FOO", "bar"},
		{"double quoted", `FOO="bar"`, "FOO", "bar"},
		{"single quoted", "FOO='bar'", "FOO", "bar"},
		{"escaped double quote", `FOO="escaped\"bar"`, "FOO", `escaped"bar`},
		{"trailing escaped backslash", `FOO="bar\\"`, "FOO", `bar\`},
		{"single quotes inside double quotes", `FOO="'d'"`, "FOO", `'d'`},
		{"yaml style", "OPTION_A: 1", "OPTION_A", "1"},
		{"yaml value with equals", "OPTION_A: Foo=bar", "OPTION_A", "Foo=bar"},
		{"non-yaml value with colon", "OPTION_A=1:B", "OPTION_A", "1:B"},
		{"export keyword", "export OPTION_A=2", "OPTION_A", "2"},
		{"export single quote newline", `export OPTION_B='\n'`, "OPTION_B", `\n`},
		{"export exportFoo", "export exportFoo=2", "exportFoo", "2"},
		{"exportFOO key", "exportFOO=2", "exportFOO", "2"},
		{"export_FOO key", "export_FOO =2", "export_FOO", "2"},
		{"export.FOO key", "export.FOO= 2", "export.FOO", "2"},
		{"export tab", "export\tOPTION_A=2", "OPTION_A", "2"},
		{"leading spaces before export", "  export OPTION_A=2", "OPTION_A", "2"},
		{"leading tab before export", "\texport OPTION_A=2", "OPTION_A", "2"},
		{"double quoted newline escape", `FOO="bar\nbaz"`, "FOO", "bar\nbaz"},
		{"dot in key", "FOO.BAR=foobar", "FOO.BAR", "foobar"},
		{"trailing equals in value", "FOO=foobar=", "FOO", "foobar="},
		{"strips trailing space", "FOO=bar ", "FOO", "bar"},
		{"preserves internal space", "KEY=value value", "KEY", "value value"},
		{"preserves internal space with newline", "KEY=value value\n", "KEY", "value value"},
		{"yaml internal space", "KEY: value value", "KEY", "value value"},
		{"yaml internal space with newline", "KEY: value value\n", "KEY", "value value"},
		{"inline comment", "FOO=bar # this is foo", "FOO", "bar"},
		{"empty value with space and inline comment", "FOO= # comment", "FOO", ""},
		{"empty value with tab and inline comment", "FOO=\t# comment", "FOO", ""},
		{"empty value with spaces and inline comment and newline", "FOO=   # comment\nBAR=ok", "FOO", ""},
		{"hash with no leading space stays value", "COLOR=#38bdf8", "COLOR", "#38bdf8"},
		{"hash inside double quotes with comment", `FOO="bar#baz" # comment`, "FOO", "bar#baz"},
		{"hash inside single quotes with comment", "FOO='bar#baz' # comment", "FOO", "bar#baz"},
		{"multiple hashes inside double quotes", `FOO="bar#baz#bang" # comment`, "FOO", "bar#baz#bang"},
		{"hash inside double quotes", `FOO="ba#r"`, "FOO", "ba#r"},
		{"hash inside single quotes", "FOO='ba#r'", "FOO", "ba#r"},
		{"double quote escapes 1", `FOO="bar\n\ b\az"`, "FOO", "bar\n baz"},
		{"double quote escapes 2", `FOO="bar\\\n\ b\az"`, "FOO", "bar\\\n baz"},
		{"double quote escapes 3", `FOO="bar\\r\ b\az"`, "FOO", "bar\\r baz"},
		{"leading space before key", " KEY =value", "KEY", "value"},
		{"multiple leading spaces before key", "   KEY=value", "KEY", "value"},
		{"leading tab before key", "\tKEY=value", "KEY", "value"},
		{"leading mixed whitespace", " \t \t\n\t \t A=a\n", "A", "a"},
		{"leading whitespace before export", " \t\t export    A=a\n", "A", "a"},
		{"trailing tabs", "A=a \t \t\n", "A", "a"},
		{"trailing tabs with export", "export A=a\t \t \n", "A", "a"},
		{"utf8 bom and crlf", "\uFEFFAPP_NAME=Todos\r\n", "APP_NAME", "Todos"},
		{"multiline urls with colons", "TEST_URLS=\"stratum+tcp://stratum.antpool.com:3333\nstratum+tcp://stratum.antpool.com:443\"", "TEST_URLS", "stratum+tcp://stratum.antpool.com:3333\nstratum+tcp://stratum.antpool.com:443"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDotEnvTest(t, tc.input, nil)
			if got[tc.key] != tc.want {
				t.Errorf("input %q: %s = %q, want %q", tc.input, tc.key, got[tc.key], tc.want)
			}
		})
	}
}

func TestDotEnvExpanding(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  map[string]string
	}{
		{
			"expands bare $VAR",
			"FOO=test\nBAR=$FOO",
			map[string]string{"FOO": "test", "BAR": "test"},
		},
		{
			"expands braced ${VAR}",
			"FOO=test\nBAR=${FOO}bar",
			map[string]string{"FOO": "test", "BAR": "testbar"},
		},
		{
			"undefined expands to empty",
			"BAR=$FOO",
			map[string]string{"BAR": ""},
		},
		{
			"expands in double quotes",
			"FOO=test\nBAR=\"quote $FOO\"",
			map[string]string{"FOO": "test", "BAR": "quote test"},
		},
		{
			"does not expand in single quotes",
			"FOO=test\nBAR='quote $FOO'",
			map[string]string{"FOO": "test", "BAR": "quote $FOO"},
		},
		{
			"escaped $VAR in double quotes",
			`FOO="foo\$BAR"`,
			map[string]string{"FOO": "foo$BAR"},
		},
		{
			"escaped ${VAR} in double quotes",
			`FOO="foo\${BAR}"`,
			map[string]string{"FOO": "foo${BAR}"},
		},
		{
			"mixed escaped and unescaped in double quotes",
			"FOO=test\nBAR=\"foo\\${FOO} ${FOO}\"",
			map[string]string{"FOO": "test", "BAR": "foo${FOO} test"},
		},
		{
			"escaped backslash before $VAR expands",
			"FOO=test\nBAR=\"foo\\\\$FOO\"",
			map[string]string{"FOO": "test", "BAR": `foo\test`},
		},
		{
			"escaped $VAR in unquoted value",
			`FOO=foo\$BAR`,
			map[string]string{"FOO": "foo$BAR"},
		},
		{
			"command substitution syntax is never expanded",
			`FOO=$(whoami)`,
			map[string]string{"FOO": "$(whoami)"},
		},
		{
			"duplicate key uses latest value",
			"DUP=first\nDUP=second\nREF=${DUP}",
			map[string]string{"DUP": "second", "REF": "second"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDotEnvTest(t, tc.input, nil)
			assertDotEnvEqual(t, got, tc.want)
		})
	}
}

func TestDotEnvErrors(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"nul byte", []byte("A=1\x00"), "NUL byte"},
		{"missing separator", []byte("JUST_A_KEY\n"), ".env:1: missing '=' or ':'"},
		{"badly formatted line", []byte("lol$wut"), ".env:1:"},
		{"empty key", []byte("=value\n"), `.env:1: invalid variable name ""`},
		{"space inside key", []byte("FOO BAR=baz\n"), ".env:1: unexpected character"},
		{"disallowed plus in key", []byte("FOO+BAR=baz\n"), ".env:1: invalid character"},
		{"disallowed at in key", []byte("FOO@BAR=baz\n"), ".env:1: invalid character"},
		{"disallowed slash in key", []byte("FOO/BAR=baz\n"), ".env:1: invalid character"},
		{"unterminated single quote", []byte("A='hello\n"), ".env:1: unterminated single quote"},
		{"unterminated double quote", []byte("A=\"hello\n"), ".env:1: unterminated double quote"},
		{"unterminated escaped quote", []byte("A=\"hello\\\""), ".env:1: unterminated double quote"},
		{"trailing text after single quote", []byte("A='ok' junk\n"), "unexpected trailing text"},
		{"trailing text after double quote", []byte("A=\"ok\" junk\n"), "unexpected trailing text"},
		{"error line number after multiline value", []byte("A=\"line1\nline2\"\nBAD LINE\n"), ".env:3:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseDotEnv(".env", tc.data, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parseDotEnv(%q) = %v, want substring %q", tc.data, err, tc.want)
			}
		})
	}
}

func TestDotEnvIgnorableOnly(t *testing.T) {
	for _, input := range []string{"", "\n", "\r\n", "\t\t ", "# Comment", "\t # comment", "# one\n# two\n"} {
		got := parseDotEnvTest(t, input, nil)
		if len(got) != 0 {
			t.Errorf("input %q = %v, want empty map", input, got)
		}
	}
}

func FuzzParseDotEnv(f *testing.F) {
	seeds := []string{
		"",
		"FOO=bar",
		"FOO= # comment",
		"FOO=#38bdf8",
		"export A='multi\nline\\'quote'\nB=\"$A\\n${C}\"",
		"OPTION_A: Foo=bar",
		"INVALID LINE",
		"A=\"unterminated\\",
		"A='x' # ok\nB=\"y\"#ok",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := parseDotEnv(".env", data, func(k string) (string, bool) {
			if k == "C" {
				return "from-host", true
			}
			return "", false
		})
		if err != nil {
			return
		}
		for k := range got {
			if k == "" {
				t.Fatal("accepted empty key")
			}
			for i := range len(k) {
				if !isDotEnvKeyChar(k[i]) {
					t.Fatalf("accepted invalid key %q", k)
				}
			}
		}
	})
}
