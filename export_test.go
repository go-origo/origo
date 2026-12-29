package origo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

// protoChannel stands for the grpc channel, which lives in its own module.
type protoChannel struct {
	files map[string][]byte
}

func (*protoChannel) Name() string                          { return "grpc" }
func (*protoChannel) Attach(channel.Key, *core.Built) error { return nil }

type exportingChannel struct{ *protoChannel }

func (c exportingChannel) ExportFiles(channel.Key) (map[string][]byte, error) { return c.files, nil }

func exportOptions(ch core.Channel) Options[core.App] {
	o := Options[core.App]{
		Env:      NewEnv(nil),
		Config:   Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(a *core.App) { a.HTTP("POST /greet").Command(greet) },
	}
	if ch != nil {
		o.Channels = append(o.Channels, ch)
	}
	return o
}

func TestBuiltinOpenAPIDump(t *testing.T) {
	_, code, out, errOut := runBuiltin(t, exportOptions(nil), "openapi:dump")
	if code != 0 || !strings.Contains(out, `"openapi"`) || !strings.Contains(out, `"/greet"`) || !strings.HasSuffix(out, "\n") {
		t.Fatalf("openapi:dump = %d %s %s", code, out, errOut)
	}
	file := filepath.Join(t.TempDir(), "openapi.json")
	if _, code, _, errOut := runBuiltin(t, exportOptions(nil), "openapi:dump", "-o", file); code != 0 {
		t.Fatalf("openapi:dump -o: %d %s", code, errOut)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != out {
		t.Fatalf("file %q differs from stdout: %v", b, err)
	}
	o := exportOptions(nil)
	o.Config = Config{Channels: []core.Channel{cli.New(cli.Config{})}}
	o.Register = func(a *core.App) { a.CLI("greet").Command(greet) }
	if _, code, _, errOut := runBuiltin(t, o, "openapi:dump"); code == 0 || !strings.Contains(errOut, "no HTTP channel") {
		t.Fatalf("openapi:dump without HTTP = %d %s", code, errOut)
	}
}

func TestBuiltinProtoDump(t *testing.T) {
	one := exportingChannel{&protoChannel{files: map[string][]byte{"greet/v1/greet.proto": []byte("syntax = \"proto3\";\n")}}}
	_, code, out, errOut := runBuiltin(t, exportOptions(one), "proto:dump")
	if code != 0 || out != "syntax = \"proto3\";\n" {
		t.Fatalf("proto:dump = %d %q %s", code, out, errOut)
	}

	two := exportingChannel{&protoChannel{files: map[string][]byte{"a/a.proto": []byte("a"), "b.proto": []byte("b")}}}
	if _, code, _, errOut := runBuiltin(t, exportOptions(two), "proto:dump"); code != 2 || !strings.Contains(errOut, "a/a.proto, b.proto") {
		t.Fatalf("two files to stdout = %d %s", code, errOut)
	}
	dir := t.TempDir()
	if _, code, out, errOut := runBuiltin(t, exportOptions(two), "proto:dump", "-o", dir); code != 0 || !strings.Contains(out, "b.proto") {
		t.Fatalf("proto:dump -o = %d %s %s", code, out, errOut)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "a", "a.proto")); err != nil || string(b) != "a" {
		t.Fatalf("a/a.proto = %q, %v", b, err)
	}
	if _, code, _, errOut := runBuiltin(t, exportOptions(two), "proto:dump", "-o", dir); code == 0 || !strings.Contains(errOut, "--force") {
		t.Fatalf("overwrite without --force = %d %s", code, errOut)
	}
	if _, code, _, errOut := runBuiltin(t, exportOptions(two), "proto:dump", "-o", dir, "--force"); code != 0 {
		t.Fatalf("--force = %d %s", code, errOut)
	}

	escape := exportingChannel{&protoChannel{files: map[string][]byte{"../x.proto": []byte("x")}}}
	if _, code, _, errOut := runBuiltin(t, exportOptions(escape), "proto:dump", "-o", t.TempDir()); code == 0 || !strings.Contains(errOut, "outside -o") {
		t.Fatalf("../x.proto = %d %s", code, errOut)
	}
	if _, code, _, errOut := runBuiltin(t, exportOptions(&protoChannel{}), "proto:dump"); code == 0 || !strings.Contains(errOut, "exports no files") {
		t.Fatalf("old grpc channel = %d %s", code, errOut)
	}
	if _, code, _, errOut := runBuiltin(t, exportOptions(nil), "proto:dump"); code == 0 || !strings.Contains(errOut, "no gRPC channel") {
		t.Fatalf("no grpc = %d %s", code, errOut)
	}
}
