//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func runCheckout(ctx context.Context, input cli.Invocation, dir, version string) (result cli.Result, err error) {
	executable, err := exec.LookPath("claude")
	if err != nil || !filepath.IsAbs(executable) {
		return result, failure("eval_runner_unavailable", "Install Claude Code on an absolute PATH entry and retry.")
	}
	binary, err := os.Executable()
	if err != nil {
		return result, err
	}
	if err := checkBinary(binary); err != nil {
		return result, err
	}
	return runInstalled(ctx, input, dir, version, executable)
}

func runInstalled(ctx context.Context, input cli.Invocation, dir, version, executable string) (result cli.Result, err error) {
	workspace, err := evalWorkspace(dir)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(workspace)) }()
	pinned := filepath.Join(workspace, "source")
	commit, err := snapshot(ctx, dir, pinned)
	if err != nil {
		return result, err
	}
	pkg, scenarios, err := loadSuite(input, pinned)
	if err != nil {
		return result, err
	}
	template := filepath.Join(workspace, "installed")
	skills, err := install(ctx, template, pinned, pkg, input.EvalSkill)
	if err != nil {
		return result, err
	}
	// Version is local metadata. Keep this separate from the paid invocation count.
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, executable, "--version")
	cmd.Dir = workspace
	info, err := agentexec.Capture(probe, cmd.Dir, cmd.Path, cmd.Env, 1024, cmd.Args[1:]...)
	fields := strings.Fields(string(info))
	if err != nil || len(fields) == 0 || !semver.IsValid("v"+fields[0]) || semver.Compare("v"+fields[0], "v2.1.314") < 0 {
		return result, failure("eval_runner_unavailable", "Use Claude Code 2.1.314 or later for the working-directory write restriction. Check claude --version.")
	}
	report := newReport(pkg, input, fields[0])
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		return runClaude(ctx, executable, in)
	}
	err = report.evaluate(ctx, workspace, template, skills, scenarios, run)
	message := report.text()
	if err == nil {
		suitePath, pathErr := pkg.EvalsPath()
		if pathErr != nil {
			return result, pathErr
		}
		err = saveResults(ctx, dir, suitePath, commit, version, time.Now().UTC(), report)
		if err == nil {
			message += "\nResults written to " + filepath.Join(suitePath, "results.json") + "."
		}
	}
	return cli.Result{Value: report, Message: message, Notices: []cli.Notice{{Code: "eval_activation_unverified", Message: "Claude Code activation has been checked with fixtures only. Confirm native discovery on this CLI version."}}}, err
}

func checkBinary(binary string) error {
	binary, err := filepath.EvalSymlinks(binary)
	if err != nil {
		return err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	for _, parent := range []string{os.TempDir(), os.Getenv("GOTMPDIR"), os.Getenv("GOCACHE"), filepath.Join(cache, "go-build"), "/tmp", "/var/tmp", "/var/folders"} {
		if parent == "" {
			continue
		}
		p, err := filepath.EvalSymlinks(parent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(p, binary)
		if err != nil {
			return err
		}
		if filepath.IsLocal(rel) {
			return errors.New("install acr outside temporary directories and the Go build cache before running evals")
		}
	}
	return nil
}

func install(ctx context.Context, dir, source string, pkg manifest.Manifest, skill string) (map[string]string, error) {
	if skill != "" {
		pkg.Artifacts.Skills = slices.DeleteFunc(pkg.Artifacts.Skills, func(s manifest.SkillArtifact) bool { return s.ID != skill })
		pkg.Artifacts.Rules = nil
		pkg.Artifacts.Scripts = nil
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	project, err := adapter.NewRootSnapshot(dir)
	if err != nil {
		return nil, err
	}
	defer project.Close()
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), claudecode.New())
	if err != nil {
		return nil, err
	}
	image := adapter.Package{Source: "github:" + pkg.Name, Root: os.DirFS(source), Manifest: pkg}
	previous := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
	intents, err := coordinator.Realize(ctx, project, []adapter.Package{image}, previous)
	if err != nil {
		return nil, err
	}
	_, err = realize.NewEngine().Run(dir, previous, intents, realize.ModeApply, func(realize.Ledger) error { return nil })
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, s := range pkg.Artifacts.Skills {
		name, err := adapter.NativeArtifactName(image.Source, s.ID)
		if err != nil {
			return nil, err
		}
		names[name] = s.ID
	}
	return names, nil
}
