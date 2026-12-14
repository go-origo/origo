package check

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"encoding/json/jsontext"
)

// Vet runs go vet on the packages patterns name in dir and returns its findings as
// errors with CodeVet and the analyzer's name as a tag.
func Vet(ctx context.Context, dir string, patterns ...string) ([]Diagnostic, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "go", append([]string{"vet", "-json", "--"}, patterns...)...) //nolint:gosec // G204: vets the packages the user named, as go vet does
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	diags, err := parseVet(&stdout, resolveBaseDir(dir))
	if err != nil {
		return nil, err
	}
	if runErr != nil {
		return nil, fmt.Errorf("go vet: %w\n%s", runErr, strings.TrimSpace(stderr.String()))
	}
	return diags, nil
}

// parseVet reads the JSON objects go vet -json writes, one per package:
// {"pkg": {"analyzer": [{"posn": "file:line:col", "message": "..."}]}}.
func parseVet(r io.Reader, baseDir string) ([]Diagnostic, error) {
	type finding struct {
		Posn    string `json:"posn"`
		Message string `json:"message"`
	}
	dec := jsontext.NewDecoder(r)
	var diags []Diagnostic
	for {
		var pkgs map[string]map[string]jsontext.Value
		if err := json.UnmarshalDecode(dec, &pkgs); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("go vet output: %w", err)
		}
		for _, pkg := range slices.Sorted(maps.Keys(pkgs)) {
			for _, analyzer := range slices.Sorted(maps.Keys(pkgs[pkg])) {
				var found []finding
				// An analyzer that fails reports {"error": "..."} instead of a list.
				if err := json.Unmarshal(pkgs[pkg][analyzer], &found); err != nil {
					var failed struct {
						Error string `json:"error"`
					}
					if json.Unmarshal(pkgs[pkg][analyzer], &failed) == nil && failed.Error != "" {
						return nil, fmt.Errorf("go vet %s in %s: %s", analyzer, pkg, failed.Error)
					}
					return nil, fmt.Errorf("go vet output for %s: %w", pkg, err)
				}
				for _, f := range found {
					file, line, col := splitPosn(f.Posn)
					diags = append(diags, Diagnostic{
						Code: CodeVet, Severity: SeverityError, Tags: []string{"vet", analyzer},
						File: relPath(baseDir, file), Line: line, Column: col,
						Message: f.Message + " (" + analyzer + ")",
					})
				}
			}
		}
	}
	return diags, nil
}

// splitPosn splits "file:line:col", where file may itself contain ':'.
func splitPosn(posn string) (string, int, int) {
	rest, colText, ok := cutLast(posn)
	if !ok {
		return posn, 0, 0
	}
	file, lineText, ok := cutLast(rest)
	if !ok {
		return rest, atoi(colText), 0
	}
	return file, atoi(lineText), atoi(colText)
}

func cutLast(s string) (string, string, bool) {
	i := strings.LastIndexByte(s, ':')
	if i < 0 {
		return s, "", false
	}
	if _, err := strconv.Atoi(s[i+1:]); err != nil {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
