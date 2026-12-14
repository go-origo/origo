package check

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type listPackage struct {
	Dir        string   `json:"Dir"`
	ImportPath string   `json:"ImportPath"`
	Name       string   `json:"Name"`
	ForTest    string   `json:"ForTest"`
	Export     string   `json:"Export"`
	Match      []string `json:"Match"`
	// CompiledGoFiles are what the compiler sees, cgo output included (go list -compiled).
	CompiledGoFiles []string          `json:"CompiledGoFiles"`
	ImportMap       map[string]string `json:"ImportMap"`
	Imports         []string          `json:"Imports"`
	Error           *listPackageError `json:"Error"`
}

type listPackageError struct {
	Err string `json:"Err"`
}

type checkedPackage struct {
	pkg   listPackage
	files []*ast.File
	info  *types.Info
}

type pkgImporter struct {
	base      types.Importer
	baseFrom  types.ImporterFrom
	importMap map[string]string
}

func (p *pkgImporter) Import(path string) (*types.Package, error) {
	return p.ImportFrom(path, "", 0)
}

func (p *pkgImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if mapped, ok := p.importMap[path]; ok {
		path = mapped
	}
	if p.baseFrom != nil {
		return p.baseFrom.ImportFrom(path, dir, mode)
	}
	return p.base.Import(path)
}

func loadPackages(ctx context.Context, dir string, patterns []string) ([]listPackage, map[string]string, map[string]listPackage, error) {
	args := make([]string, 0, 6+len(patterns))
	args = append(args, "list", "-deps", "-export", "-compiled", "-json", "--")
	args = append(args, patterns...)

	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // G204: invokes go list with CLI package patterns after --
	if dir != "" {
		cmd.Dir = dir
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("go list: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, fmt.Errorf("go list: %w", err)
	}
	targets, exports, all, decodeErr := decodeList(stdout)
	_, _ = io.Copy(io.Discard, stdout) // after a decode error, let go list finish writing
	if err := cmd.Wait(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, nil, nil, fmt.Errorf("go list: %w: %s", err, msg)
		}
		return nil, nil, nil, fmt.Errorf("go list: %w", err)
	}
	if decodeErr != nil {
		return nil, nil, nil, decodeErr
	}
	return targets, exports, all, nil
}

// decodeList returns the packages matching the patterns, the export data of
// every package, and every package by import path.
func decodeList(r io.Reader) ([]listPackage, map[string]string, map[string]listPackage, error) {
	exports := make(map[string]string)
	all := make(map[string]listPackage)
	var targets []listPackage
	seen := make(map[string]bool)
	dec := jsontext.NewDecoder(r)
	for {
		var pkg listPackage
		err := json.UnmarshalDecode(dec, &pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, nil, fmt.Errorf("decode go list output: %w", err)
		}
		if pkg.ForTest != "" {
			continue
		}
		all[pkg.ImportPath] = pkg
		if pkg.Export != "" {
			exports[pkg.ImportPath] = pkg.Export
		}
		if len(pkg.Match) == 0 {
			continue
		}
		if pkg.Error != nil {
			return nil, nil, nil, fmt.Errorf("%s: %s", pkg.ImportPath, pkg.Error.Err)
		}
		if !seen[pkg.ImportPath] {
			seen[pkg.ImportPath] = true
			targets = append(targets, pkg)
		}
	}
	return targets, exports, all, nil
}

func resolveBaseDir(dir string) string {
	base := dir
	if base == "" {
		wd, err := os.Getwd()
		if err != nil {
			return ""
		}
		base = wd
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		return base
	}
	return abs
}

func relPath(baseDir, filename string) string {
	if baseDir == "" {
		return filepath.ToSlash(filename)
	}
	rel, err := filepath.Rel(baseDir, filename)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(filename)
	}
	return filepath.ToSlash(rel)
}
