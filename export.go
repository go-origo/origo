package origo

import (
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/web"
)

func openapiDump[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w io.Writer) error {
	fs := flags("openapi:dump")
	out := fs.String("o", "", "write to this file instead of stdout")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	var spec []byte
	err = withApp[S, P](o, func(a *S, built *core.Built, _ *manifest.Manifest) error {
		if !built.HasChannel(channel.Key{}, "http") {
			return errors.New("openapi:dump: the app has no HTTP channel")
		}
		app, ok := any(a).(web.App)
		if !ok {
			return fmt.Errorf("origo: %T hides core.Core's Channel method: rename its own", a)
		}
		spec, err = web.Spec(app)
		return err
	})
	if err != nil {
		return err
	}
	if len(spec) == 0 || spec[len(spec)-1] != '\n' {
		spec = append(spec, '\n')
	}
	if *out == "" {
		_, err = w.Write(spec)
		return err
	}
	return os.WriteFile(*out, spec, 0o644) //nolint:gosec // G306: an API description meant to be read and committed
}

func protoDump[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w io.Writer) error {
	fs := flags("proto:dump")
	dir := fs.String("o", "", "write the files under this directory instead of printing the only one")
	force := fs.Bool("force", false, "overwrite files that exist under -o")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	var files map[string][]byte
	err = withApp[S, P](o, func(a *S, built *core.Built, _ *manifest.Manifest) error {
		files, err = exportFiles(a, built)
		return err
	})
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("proto:dump: the app has no gRPC commands")
	}
	names := slices.Sorted(maps.Keys(files))
	if *dir == "" {
		if len(files) > 1 {
			return usage("the app has %d proto files (%s): write them with -o dir", len(files), strings.Join(names, ", "))
		}
		_, err = w.Write(files[names[0]])
		return err
	}
	for _, name := range names {
		if !validExport(name) {
			return fmt.Errorf("proto:dump: the channel named a file %q outside -o", name)
		}
		p := filepath.Join(*dir, filepath.FromSlash(name))
		if !*force {
			if _, err := os.Lstat(p); err == nil {
				return fmt.Errorf("proto:dump: %s exists: pass --force to overwrite it", p)
			} else if !errors.Is(err, iofs.ErrNotExist) {
				return err
			}
		}
	}
	for _, name := range names {
		p := filepath.Join(*dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(p, files[name], 0o644); err != nil { //nolint:gosec // G306: a schema meant to be read and committed
			return err
		}
		_, _ = fmt.Fprintf(w, "wrote %s\n", p)
	}
	return nil
}

// exportFiles returns the files of the first of a's channels that exports any.
func exportFiles(a any, built *core.Built) (map[string][]byte, error) {
	app, ok := a.(interface {
		Channel(channel.Key, string) (core.Channel, error)
	})
	if !ok {
		return nil, fmt.Errorf("origo: %T hides core.Core's Channel method: rename its own", a)
	}
	for _, name := range channel.Names {
		if !built.HasChannel(channel.Key{}, name) {
			continue
		}
		ch, err := app.Channel(channel.Key{}, name)
		if err != nil {
			return nil, err
		}
		if fe, ok := ch.(channel.FileExporter); ok {
			return fe.ExportFiles(channel.Key{})
		}
	}
	if built.HasChannel(channel.Key{}, "grpc") {
		return nil, errors.New("proto:dump: the app's grpc channel exports no files: use a github.com/go-origo/origo/grpc release as recent as origo's")
	}
	return nil, errors.New("proto:dump: the app has no gRPC channel")
}

// validExport reports whether name is a relative, clean, slash-separated path.
func validExport(name string) bool {
	return name != "" && iofs.ValidPath(name) && path.Clean(name) == name && !strings.Contains(name, "\\")
}
