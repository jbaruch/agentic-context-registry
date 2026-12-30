package publishapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

type validationResult struct {
	Valid   bool     `json:"valid"`
	Name    string   `json:"name"`
	Version string   `json:"version"`
	Files   []string `json:"files"`
}

func validateAt(ctx context.Context, root string, in cli.Invocation) (cli.Result, error) {
	if err := ctx.Err(); err != nil {
		return cli.Result{}, err
	}
	// Git is optional here: a directory outside a work tree is walked whole, and
	// one inside it skips what Git ignores so validate lists what publish will read.
	if info, statErr := os.Stat(root); statErr == nil && !info.IsDir() {
		failure := cli.Error{Code: publish.CodeGitAccess, ExitCode: cli.ExitOperational, Actionable: true}
		const message = "Pass the package directory containing agent-plugin.yaml. Nothing was written."
		// The suggested command cleans its argument. A symlink followed by ..
		// can make that command select a different package.
		path := in.ValidationPath
		if filepath.Clean(path) == strings.TrimPrefix(path, "."+string(filepath.Separator)) && filepath.Base(path) == manifest.Filename {
			in.ValidationPath = filepath.Dir(path)
			return cli.Result{}, failure.WithMessage(message+"\nRun %s", in.AuthorCommand())
		}
		return cli.Result{}, failure.WithMessage(message)
	}
	list, err := publish.PackageListing(ctx, root)
	var value manifest.Manifest
	var files []string
	if err == nil {
		value, files, err = manifest.LoadListed(root, list)
	}
	if err != nil {
		failure := &cli.Error{ExitCode: cli.ExitOperational, Code: "operation_failed", Message: fmt.Sprintf("validate package: %v", err), Cause: err}
		failure.TextMessage = diagnostic.Escape(failure.Message)
		var gitFailure *publish.Error
		if errors.As(err, &gitFailure) {
			failure.Code = gitFailure.Code
			if gitFailure.TextMessage != "" {
				failure.TextMessage = "validate package: " + gitFailure.TextMessage
			}
		}
		if errors.Is(err, os.ErrNotExist) {
			var pathErr *os.PathError
			if errors.As(err, &pathErr) && pathErr.Path == manifest.Filename {
				directory, err := filepath.EvalSymlinks(root)
				if err != nil {
					return cli.Result{}, failure
				}
				failure.Actionable = true
				return cli.Result{}, failure.WithMessage("Missing package manifest. Create %s at the package root.\nRun %s", diagnostic.ShellCommand(filepath.Join(directory, manifest.Filename)), in.AuthorCommand())
			}
		}
		var decode *manifest.DecodeError
		if errors.As(err, &decode) {
			failure.Actionable = true
			// Preserve symlink/.. exactly as the OS opened it.
			path := filepath.Join(root, manifest.Filename)
			if filepath.Clean(root) != root {
				path = root + string(filepath.Separator) + manifest.Filename
			}
			return cli.Result{}, failure.WithMessage("YAML error in %s: %s\nNothing was written. Fix the manifest, then run %s", path, decode.Err, in.AuthorCommand())
		}
		var invalid *manifest.ValidationErrors
		if errors.As(err, &invalid) && len(invalid.Issues) > 0 {
			failure.TextMessage = "validate package: " + invalid.TextMessage()
			failure.Code = string(invalid.Issues[0].Code)
			failure.Field = invalid.Issues[0].Field
			return validationFailure(failure, invalid, string(in.AuthorCommand()))
		}
		return cli.Result{}, failure
	}
	if err := ctx.Err(); err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Message: fmt.Sprintf("Package %s@%s is valid with %d distribution files.", value.Name, value.Version, len(files)), Value: validationResult{true, value.Name, value.Version, files}}, nil
}

func validationFailure(failure *cli.Error, invalid *manifest.ValidationErrors, retry string) (cli.Result, error) {
	issues := invalid.Issues
	type issue struct {
		Code    manifest.ErrorCode `json:"code"`
		Field   string             `json:"field"`
		Path    string             `json:"path,omitempty"`
		Message string             `json:"message"`
	}
	details := make([]issue, 0, len(issues))
	var examples, other []string
	var declaration manifest.ValidationError
	paths := make(map[string]bool)
	rules := 0
	hasSupportFile := false
	for _, item := range issues {
		details = append(details, issue{item.Code, item.Field, item.Path, item.Message})
		if item.Code == manifest.CodePathNotFound && item.Path != "" {
			hasSupportFile = hasSupportFile || item.TrackedSupportFile
			if !paths[item.Path] || !item.TrackedSupportFile {
				declaration = item
			}
			if paths[item.Path] {
				continue
			}
			paths[item.Path] = true
			if strings.HasPrefix(item.Field, "artifacts.rules[") {
				rules++
			}
			if len(examples) < 2 {
				examples = append(examples, strconv.Quote(item.Path))
			}
		} else {
			other = append(other, item.TextMessage())
		}
	}
	missing := len(paths)
	if missing == 0 {
		return cli.Result{}, failure
	}
	var summary, fix string
	if missing == 1 && declaration.TrackedSupportFile {
		summary = fmt.Sprintf("Tracked skill file %s is missing.", examples[0])
		fix = "Restore the file, or stage its deletion in Git if you meant to remove it."
	} else if missing > 1 && hasSupportFile {
		summary = fmt.Sprintf("%d package files or paths are missing, including %s.", missing, strings.Join(examples, " and "))
		fix = "Restore missing files or correct their declarations. Stage intentional deletions of skill support files in Git."
	} else if missing == 1 {
		summary = fmt.Sprintf("%s declares a missing path.", declaration.Field)
		repair := declaration.Path
		if declaration.MissingDirectory {
			repair = filepath.ToSlash(filepath.Join(repair, "SKILL.md"))
		}
		fix = fmt.Sprintf("Create %q or correct the path in agent-plugin.yaml.", repair)
		if len(issues) == 1 && invalid.ArtifactCount > 1 {
			fix = fmt.Sprintf("Create %q or remove the entry from agent-plugin.yaml.", repair)
		}
	} else {
		fix = "Restore the missing files or update their paths in agent-plugin.yaml."
		summary = fmt.Sprintf("%d declared paths are missing, including %s.", missing, strings.Join(examples, " and "))
		if len(other) == 0 && rules == missing {
			summary = fmt.Sprintf("%d declared rule files are missing, including %s.", missing, strings.Join(examples, " and "))
		}
	}

	fix += " Nothing was written. Run " + retry
	failure.Actionable = true
	lines := append(append([]string{summary}, other...), fix)
	failure.Message = strings.Join(lines, " ")
	failure.TextMessage = strings.Join(lines, "\n")
	return cli.Result{Value: struct {
		Issues []issue `json:"issues"`
	}{details}}, failure
}
