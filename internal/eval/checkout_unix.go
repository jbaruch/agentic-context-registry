//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/antigravity"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type prepareRunner func(context.Context, string, string, revision, *runReport) (runner, []cli.Notice, error)

// Public IDs restrict publication only. The CLI selects the model.
func native(id string) (command string, prepare prepareRunner, public []string) {
	switch id {
	case "antigravity":
		return "agy", prepareAntigravity, []string{"gemini-3.8-flash", "gemini-4-hydrogen-medium"}
	case "cursor":
		return "cursor-agent", prepareCursor, []string{"gpt-5", "sonnet-4-thinking"}
	case "copilot":
		return "copilot", prepareCopilot, []string{"gpt-5.4"}
	case "claude-code":
		return "claude", prepareClaude, claudeModels
	case "grok":
		return "grok", prepareGrok, []string{"grok-4.7"}
	case "codex":
		return "codex", prepareCodex, []string{"gpt-6.2-sol"}
	}
	return "", nil, nil
}

func runCheckout(ctx context.Context, input cli.Invocation, dir, version string) (result cli.Result, err error) {
	command, prepare, _ := native(input.EvalRunner)
	executable, err := agentexec.AbsoluteExecutable(command)
	if err != nil && input.EvalRunner == "antigravity" {
		executable, err = agentexec.AbsoluteExecutable("antigravity")
	}
	if err != nil && input.EvalRunner == "cursor" {
		for _, alias := range []string{"agent", "cursor"} {
			if path, lookup := agentexec.AbsoluteExecutable(alias); lookup == nil {
				executable, err = path, nil
				break
			}
		}
	}
	if err != nil {
		return result, failure("eval_runner_unavailable", "Install %s on an absolute PATH entry and retry.", command)
	}
	binary, err := os.Executable()
	if err != nil {
		return result, err
	}
	if err := checkBinary(binary); err != nil {
		return result, err
	}
	return runInstalled(ctx, input, dir, version, executable, prepare)
}

func runInstalled(ctx context.Context, input cli.Invocation, dir, version, executable string, prepare prepareRunner) (result cli.Result, err error) {
	workspace, err := evalWorkspace(dir)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(workspace)) }()
	pinned := filepath.Join(workspace, "source")
	rev, err := snapshot(ctx, dir, pinned, input.EvalSkill, true)
	if err != nil {
		return result, err
	}
	_, rev.scenarios, err = loadSuite(input, pinned, rev.pkg)
	if err != nil {
		return result, err
	}
	var contentHash string
	if input.EvalSkill == "" {
		contentHash, err = dependency.HashPackageFiles(pinned, rev.pkg)
		if err != nil {
			return result, err
		}
	}
	template := filepath.Join(workspace, "installed")
	report := &runReport{
		Package: rev.pkg.Name, Version: rev.pkg.Version, Agent: input.EvalRunner,
		Repeats: input.EvalRepeats, Run: true, progress: input.Progress,
	}
	path, err := filepath.Abs(filepath.Join(dir, rev.suite, "results.json"))
	if err != nil {
		return result, err
	}
	report.Results = resultFile{Path: path, Status: "unchanged", Reason: "Run stopped before saving."}
	if input.EvalSkill != "" {
		report.Skill = &input.EvalSkill
		report.Results.Reason = "Single-skill runs are display-only."
	}
	run, notices, err := prepare(ctx, executable, template, rev, report)
	if err != nil {
		return result, err
	}
	err = report.evaluate(ctx, workspace, template, rev.scenarios, run)
	if report.activationUnverified {
		notices = append(notices, cli.Notice{Code: "eval_activation_unverified", Message: "Check skill discovery. At least one package run lacked evidence of the expected activation."})
	}
	models := "Solver model: " + modelList(report.models[solve]) + ", judge model: " + modelList(report.models[judge]) + "."
	var notice cli.Notice
	if report.Model == nil || report.JudgeModel == nil {
		notice = cli.Notice{Code: "eval_model_unverified", Message: "Model consistency unverified."}
	} else if *report.Model != *report.JudgeModel {
		notice = cli.Notice{Code: "eval_model_mismatch", Message: "Solver and judge models differ."}
	}
	if notice.Code != "" {
		models += " " + notice.Message
		notice.Message = models
		notice.JSONOnly = true
		notices = append(notices, notice)
	}
	message := report.text(models)
	if err == nil && report.Skill == nil {
		err = saveResults(ctx, dir, rev, contentHash, version, time.Now().UTC(), report)
		if err == nil {
			if report.droppedResults != "" {
				message += "\n" + report.droppedResults
				notices = append(notices, cli.Notice{Code: "eval_results_dropped", Message: report.droppedResults, JSONOnly: true})
			}
			report.Results.Status, report.Results.Reason = "written", "Whole-package run graded."
		} else {
			report.Results.Reason = "Could not save scores."
		}
	}
	message += fmt.Sprintf("\nResults %s: %s. %s", report.Results.Status, diagnostic.Escape(path), report.Results.Reason)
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

func (rev revision) install(ctx context.Context, dir string, target adapter.Adapter) error {
	pkg := rev.pkg
	if rev.skill != "" {
		pkg.Artifacts.Skills = slices.DeleteFunc(slices.Clone(pkg.Artifacts.Skills), func(s manifest.SkillArtifact) bool { return s.ID != rev.skill })
		pkg.Artifacts.Rules = nil
		pkg.Artifacts.Scripts = nil
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), target)
	if err != nil {
		return err
	}
	image := adapter.Package{Source: "github:" + pkg.Name, Root: os.DirFS(rev.source), Manifest: pkg}
	previous := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
	intents, messages, err := coordinator.RealizeWithNotices(ctx, adapter.SnapshotFromRoot(root), []adapter.Package{image}, previous)
	if err != nil {
		return err
	}
	if _, ok := target.(antigravity.Adapter); ok {
		intents, err = antigravitySurfaces(ctx, adapter.SnapshotFromRoot(root), image, intents)
		if err != nil {
			return err
		}
	}
	// The workspace owns this fresh tree. Exclusive creation rejects duplicate
	// outputs and cancellation discards the whole template.
	for _, intent := range intents {
		if err := ctx.Err(); err != nil {
			return err
		}
		if intent.Action != "" && intent.Action != realize.ActionEnsure {
			return errors.New("expected only new files for the eval template")
		}
		if err := intent.ValidateLocation(root); err != nil {
			return err
		}
		file := publish.File{Path: intent.Path, Mode: os.FileMode(intent.Mode), Content: intent.Content}
		if err := file.Materialize(dir); err != nil {
			return err
		}
	}
	for _, n := range messages {
		cli.ReportNotice(ctx, cli.Notice{Code: n.Code, Message: n.Message, TextMessage: n.TextMessage})
	}
	// Native hook wrappers resolve their translator from this project marker.
	// Keep it in the template so the blind judge excludes it from evidence.
	return os.WriteFile(filepath.Join(dir, "agents.yaml"), []byte("schemaVersion: 2\n"), 0600)
}
