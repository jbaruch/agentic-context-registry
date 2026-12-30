//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"golang.org/x/mod/semver"
)

func runCheckout(ctx context.Context, input cli.Invocation, dir, version string) (result cli.Result, err error) {
	executable, err := agentexec.AbsoluteExecutable("claude")
	if err != nil {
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
	rev, err := snapshot(ctx, dir, pinned)
	if err != nil {
		return result, err
	}
	pkg, scenarios, err := selectSuite(input, pinned, rev.pkg)
	if err != nil {
		return result, err
	}
	template := filepath.Join(workspace, "installed")
	skills, err := install(ctx, template, pinned, pkg, input.EvalSkill)
	if err != nil {
		return result, err
	}
	// Version is local metadata. Keep this separate from the paid invocation count.
	probeDir, err := os.MkdirTemp(workspace, "probe-*")
	if err != nil {
		return result, err
	}
	probe, args := scratchCommand(probeDir, executable, []string{"--version"})
	infoBytes, err := agentexec.Capture(ctx, probeDir, probe, nil, 1024, args...)
	if err != nil {
		return result, failure("eval_runner_unavailable", "Enable %s to run Claude with scratch-only writes.", probe)
	}
	fields := strings.Fields(string(infoBytes))
	if len(fields) == 0 || !semver.IsValid("v"+fields[0]) || semver.Compare("v"+fields[0], "v2.1.314") < 0 {
		return result, failure("eval_runner_unavailable", "Use Claude Code 2.1.314 or later for the working-directory write restriction. Check claude --version.")
	}
	report := newReport(pkg, input, fields[0])
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		return runClaude(ctx, executable, in)
	}
	err = report.evaluate(ctx, workspace, template, skills, scenarios, run)
	message := report.text()
	if err == nil && report.Skill == nil {
		suitePath, pathErr := pkg.EvalsPath()
		if pathErr != nil {
			return result, pathErr
		}
		err = saveResults(ctx, dir, suitePath, rev.commit, version, time.Now().UTC(), report)
		if err == nil {
			message += "\nResults written to " + filepath.Join(suitePath, "results.json") + "."
		}
	}
	notices := []cli.Notice{{Code: "eval_activation_unverified", Message: "Confirm native skill discovery on this CLI version."}}
	return cli.Result{Value: report, Message: message, Notices: notices}, err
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
	var forbidden []os.FileInfo
	for _, p := range []string{os.TempDir(), os.Getenv("GOTMPDIR"), os.Getenv("GOCACHE"), filepath.Join(cache, "go-build"), "/tmp", "/var/tmp", "/var/folders"} {
		info, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		forbidden = append(forbidden, info)
	}
	if _, err := agentexec.CheckAncestors(filepath.Dir(binary), false, forbidden...); err != nil {
		return errors.New("install acr outside temporary directories and the Go build cache before running evals")
	}
	return nil
}

func install(ctx context.Context, dir, source string, pkg manifest.Manifest, skill string) (skillSet, error) {
	all := pkg.Artifacts.Skills
	if skill != "" {
		pkg.Artifacts.Skills = slices.DeleteFunc(slices.Clone(all), func(s manifest.SkillArtifact) bool { return s.ID != skill })
		pkg.Artifacts.Rules = nil
		pkg.Artifacts.Scripts = nil
	}
	ctx, err := realize.NewTemplateRoot(ctx, dir)
	if err != nil {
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
	intents, messages, err := coordinator.RealizeWithNotices(ctx, project, []adapter.Package{image}, previous)
	if err != nil {
		return nil, err
	}
	_, err = realize.NewEngine().RunStateFiles(ctx, dir, previous, previous, intents, realize.ModeApply, func(realize.Ledger) ([]realize.StateFile, error) { return nil, nil })
	if err != nil {
		return nil, err
	}
	for _, n := range messages {
		cli.ReportNotice(ctx, cli.Notice{Code: n.Code, Message: n.Message, TextMessage: n.TextMessage})
	}
	skills := skillSet{}
	for _, s := range all {
		name, err := adapter.NativeArtifactName(image.Source, s.ID)
		if err != nil {
			return nil, err
		}
		selected := skill == "" || s.ID == skill
		descriptor := filepath.Join(source, s.Path, "SKILL.md")
		if selected {
			descriptor = filepath.Join(dir, ".claude", "skills", name, "SKILL.md")
		}
		content, err := os.ReadFile(descriptor)
		if err != nil {
			return nil, err
		}
		fields, _, err := adapter.ParseFrontmatter(content, "package skill")
		if err != nil {
			return nil, err
		}
		alias, _ := fields["name"].(string)
		for _, n := range []string{name, alias} {
			if n == "" {
				continue
			}
			if old, ok := skills[n]; ok && old.id != s.ID {
				return nil, errClaudeActivation
			}
			skills[n] = projectedSkill{s.ID, selected}
		}
	}
	return skills, nil
}
