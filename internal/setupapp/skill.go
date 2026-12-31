package setupapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/copilot"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/grok"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

type skillItem struct {
	textRemedy  string
	plan        *skillPlan
	Agent       string      `json:"agent"`
	Path        string      `json:"path"`
	Status      string      `json:"status"`
	Files       []skillFile `json:"files,omitempty"`
	NextCommand string      `json:"nextCommand,omitempty"`
	Remedy      string      `json:"remedy,omitempty"`
}

func skillLocation(agent string, project bool) (directory, override string) {
	if project {
		switch agent {
		case "claude-code":
			return claudecode.SkillsRoot, ""
		case "codex":
			return codex.SkillsRoot, ""
		case "cursor":
			return cursor.SkillsRoot, ""
		case "grok":
			return grok.SkillsRoot, ""
		case "copilot":
			return copilot.SkillsRoot, ""
		case "antigravity":
			return realize.SharedSurfaceRoot, ""
		}
	}
	switch agent {
	case "claude-code":
		return claudecode.SkillsRoot, os.Getenv("CLAUDE_CONFIG_DIR")
	case "codex":
		return realize.SharedSurfaceRoot, os.Getenv("CODEX_HOME")
	case "cursor":
		return cursor.SkillsRoot, ""
	case "grok":
		return grok.SkillsRoot, ""
	case "copilot", "antigravity":
		return realize.SharedSurfaceRoot, ""
	}
	return "", ""
}

// RunSkill runs the bundled skill lifecycle independently of realization.
func RunSkill(ctx context.Context, invocation cli.Invocation, host setup.Host, version string, prompter *TerminalPrompter) (result cli.Result, err error) {
	plans := make(map[string]*skillPlan)
	defer reportSkillStages(ctx, plans, &result)
	base := host.Home
	agents := invocation.Agents
	if invocation.SkillProject {
		// Like list and check, the project is the working directory.
		var err error
		base, err = os.Getwd()
		if err != nil {
			return cli.Result{}, err
		}
		if len(agents) == 0 {
			_, err := os.Lstat(filepath.Join(base, dependency.ProjectFilename))
			if err == nil {
				stored, err := setup.Stored(base)
				if err != nil {
					return cli.Result{}, err
				}
				agents = stored.Agents
				if agents == nil {
					agents = []string{}
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return cli.Result{}, err
			}
		}
	}
	if agents == nil {
		agents = setup.Installed(host)
	}
	if len(agents) > 0 {
		var err error
		agents, err = supportedAgents(agents)
		if err != nil {
			return cli.Result{}, err
		}
	}

	items := make([]skillItem, 0, len(agents))
	var message strings.Builder
	markdown, reference := cli.BundledSkill(version), cli.SkillCLIReference()
	var edits, personal []*skillPlan
	wrote := false
	for _, agent := range agents {
		directory, override := skillLocation(agent, invocation.SkillProject)
		root := base
		if override != "" {
			root, directory = override, "skills"
		}
		if directory == "" || root == "" {
			result.Notices = append(result.Notices, cli.Notice{Code: "skill_path_unknown", TextMessage: diagnostic.Textf("Skipped %s because its skill directory could not be determined.\nSet the home directory and retry.", agent), Message: fmt.Sprintf("Skipped %s because its skill directory could not be determined.", agent)})
			continue
		}
		if !invocation.SkillProject {
			root = filepath.Join(root, filepath.Dir(directory))
			directory = filepath.Base(directory)
		}
		root, err := filepath.Abs(root)
		if err != nil {
			return result, err
		}
		path := filepath.Join(root, directory, "acr")
		if !invocation.SkillProject {
			root = skillConfigRoot(root)
		}
		key := filepath.Join(root, directory, "acr")
		p := plans[key]
		if p == nil {
			p = &skillPlan{base: root, path: filepath.Join(directory, "acr")}
			plans[key] = p
		}
		items = append(items, skillItem{Agent: agent, Path: path, plan: p})
	}
	var inspectErr error
	for i := range items {
		item := &items[i]
		p := item.plan
		if len(p.agents) == 0 {
			if !invocation.SkillProject {
				p.shareConfig(items[i+1:])
			}
			inspectErr = p.inspect(ctx, invocation, markdown, reference)
			if invocation.Subcommand == "setup" && inspectErr == nil && p.editedHash != "" && (p.conflictPath == "" || p.conflictPath == "SKILL.md") {
				edits = append(edits, p)
			} else if invocation.Subcommand == "setup" && p.personalHash != "" {
				personal = append(personal, p)
			}
		}
		p.agents = append(p.agents, item.Agent)
		if inspectErr != nil {
			item.Status = "failed"
			items = items[:i+1]
			break
		}
	}
	cancelled := func(err error) (cli.Result, error) {
		return result, cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled", Cause: err, Actionable: true}.WithMessage("Skill operation cancelled. Nothing was written.")
	}
	interactive := inspectErr == nil && !invocation.DryRun && invocation.Output != cli.OutputJSON && prompter != nil && prompter.Interactive()
	if interactive && len(edits) > 0 {
		replace, err := prompter.confirmSkillEdits(ctx, edits)
		if errors.Is(err, context.Canceled) {
			return cancelled(err)
		}
		if err != nil {
			return result, cli.NewActionableError(cli.Error{Message: err.Error(), Cause: err})
		}
		if replace {
			for _, p := range edits {
				approved := &skillPlan{base: p.base, path: p.path, agents: p.agents, approvedHash: p.editedHash}
				if err := approved.inspect(ctx, invocation, markdown, reference); err != nil {
					return result, diagnostic.WithContext(fmt.Sprintf("inspect skill at %s", filepath.Join(p.base, p.path)), err)
				}
				*p = *approved
			}
		}
	}
	if interactive {
		var approved []*skillPlan
		for _, p := range personal {
			dir := filepath.Join(p.base, p.path)
			prompt := diagnostic.Textf("%s is a personal skill. Move it to %s and install ACR here? [y/N] ", filepath.Join(dir, "SKILL.md"), filepath.Join(dir, p.backupName))
			yes, err := prompter.confirmSkillChange(ctx, prompt, "check terminal input and rerun acr skill setup")
			if errors.Is(err, context.Canceled) {
				return cancelled(err)
			}
			if err != nil {
				return result, cli.NewActionableError(cli.Error{Message: err.Error(), Cause: err})
			}
			if yes {
				approved = append(approved, p)
			}
		}
		var recovery strings.Builder
		for _, p := range approved {
			backup := filepath.Join(p.base, p.path, p.backupName)
			if err := p.savePersonal(ctx, markdown, reference); err != nil {
				result.Message = recovery.String()
				return result, diagnostic.WithContext(fmt.Sprintf("save personal skill at %s", backup), err)
			}
			entry := filepath.Join(p.base, p.path, "SKILL.md")
			// Remove first, so the restore never meets ACR's own SKILL.md, and mv -n
			// never overwrites a file that is already there.
			restore := "acr skill remove" + scopeFlag(invocation) + " --agent " + strings.Join(p.agents, " --agent ") + " && " + string(diagnostic.ShellCommand("mv", "-n", backup, entry))
			message.WriteString(diagnostic.Textf("%s: saved your skill as %s. To restore it, run:\n%s\n", strings.Join(p.agents, ", "), filepath.Base(backup), restore))
			recovery.WriteString(diagnostic.Textf("Moved %s to %s. To restore it, run %s\n", entry, backup, diagnostic.ShellCommand("mv", "-n", backup, entry)))
		}
	}
	for i := range items {
		item := &items[i]
		if item.Status == "failed" {
			continue
		}
		p := item.plan
		item.Status, item.Files = p.status, p.files
		if interactive && p.personalHash != "" {
			item.Status, item.Files = "kept your personal SKILL.md and skipped ACR setup", nil
			continue
		}
		if p.conflictPath != "" || p.editedHash != "" || p.setupRecommended {
			command := fmt.Sprintf("acr skill setup%s --agent %s", scopeFlag(invocation), item.Agent)
			if p.setupRecommended {
				item.NextCommand = command
			} else if p.conflictPath == "" {
				item.NextCommand = command + " --replace-edited"
			} else {
				result.ExitCode = cli.ExitConflict
				entry := filepath.Join(item.Path, p.conflictPath)
				item.Remedy = fmt.Sprintf("Resolve the conflict at %s before retrying %s.", entry, command)
				if p.status == "blocked" {
					item.Remedy = fmt.Sprintf("Replace the receipt symlink at %s with a regular file and retry.", entry)
				} else if p.personalHash != "" {
					move := diagnostic.ShellCommand("mv", "-n", entry, filepath.Join(item.Path, p.backupName))
					const guidance = "%s is your own skill, so setup skipped it. To install ACR there, run:\n%s && %s"
					item.Remedy = fmt.Sprintf(guidance, entry, move, command)
					item.textRemedy = diagnostic.Textf(guidance, entry, move, command)
				} else if p.conflictPath == "SKILL.md" && p.editedHash != "" {
					item.Remedy = fmt.Sprintf("Restore %s or run %s --replace-edited to replace it.", entry, command)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		if message.Len() != 0 {
			return result, diagnostic.WithContext(message.String(), err)
		}
		return cancelled(err)
	}
	preview := invocation.DryRun
	var conflict *cli.Error
	seen := make(map[*skillPlan]bool)
	var opErr error
	for i := range items {
		item := &items[i]
		p := item.plan
		if seen[p] {
			continue
		}
		seen[p] = true
		if item.Status == "failed" {
			opErr = inspectErr
		} else if !preview && p.changes() {
			opErr = p.apply(ctx, markdown, reference)
			wrote = wrote || opErr == nil
			if opErr == nil && !invocation.SkillProject && !p.existed && invocation.Subcommand == "setup" {
				// A first install makes previously missing aliases comparable.
				p.shareConfig(items[i+1:])
			}
		}
		if opErr != nil {
			item.Status = "failed"
			item.Files = nil
			items = items[:i+1]
		}
		line := item.summary(strings.Join(p.agents, ", "), preview)
		if item.Remedy != "" && conflict == nil {
			conflict = cli.NewActionableError(cli.Error{
				ExitCode: cli.ExitConflict, Code: "skill_conflict", Field: item.Path,
				Message:     fmt.Sprintf("Skill %s conflicts with existing files at %s.", invocation.Subcommand, item.Path),
				TextMessage: strings.TrimSuffix(line, "\n"), Remedy: item.Remedy,
			})
		} else {
			message.WriteString(line)
		}
		if opErr != nil {
			opErr = diagnostic.WithContext(fmt.Sprintf("%s skill at %s", item.Agent, item.Path), opErr)
			break
		}
	}
	if len(items) == 0 {
		if invocation.Subcommand == "setup" {
			remedy := "Run acr skill setup" + scopeFlag(invocation) + " --agent NAME (codex, claude-code, cursor, antigravity, grok or copilot)."
			result.ExitCode = cli.ExitConflict
			opErr = cli.NewActionableError(cli.Error{ExitCode: cli.ExitConflict, Code: "no_skill_agent", Message: "No agent selected.", Remedy: remedy, TextMessage: "No agent selected. " + remedy})
			preview = true
		} else {
			message.WriteString("No agent skill directories selected.\n")
		}
	}
	if preview || conflict != nil && !wrote && opErr == nil {
		message.WriteString("Nothing was written.\n")
	}
	result.Message = strings.TrimSuffix(message.String(), "\n")
	result.Value = map[string]any{"agents": items, "dryRun": invocation.DryRun}
	if conflict != nil {
		if opErr == nil {
			return result, conflict
		}
		result.Message = conflict.TextMessage + "\n" + result.Message
	}
	if opErr != nil && diagnostic.AdviceText(opErr) != "" {
		return result, cli.NewActionableError(cli.Error{Message: opErr.Error(), Cause: opErr})
	}
	return result, opErr
}

// Different spellings can refer to the same configuration directory on disk.
func (p *skillPlan) shareConfig(remaining []skillItem) {
	info, err := os.Stat(p.base)
	if err != nil {
		return // Inspection reports inaccessible directories.
	}
	for i := range remaining {
		item := &remaining[i]
		if item.plan == p || item.plan.path != p.path {
			continue
		}
		if other, err := os.Stat(item.plan.base); err == nil && os.SameFile(info, other) {
			item.plan = p
			if len(p.agents) != 0 {
				p.agents = append(p.agents, item.Agent)
			}
		}
	}
}

// Resolve existing configuration ancestors even before the first install creates
// the config directory. Unresolvable roots retain their normal inspection errors.
func skillConfigRoot(root string) string {
	for path := root; ; path = filepath.Dir(path) {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(resolved, strings.TrimPrefix(root, path))
		}
		if !errors.Is(err, os.ErrNotExist) || path == filepath.Dir(path) {
			return root
		}
	}
}

// Inspect the directories after the operation and after any confirmation or error.
func reportSkillStages(ctx context.Context, plans map[string]*skillPlan, result *cli.Result) {
	if ctx.Err() != nil {
		// A cancelled command can still inventory retained files. Bound the lock
		// wait so a competing writer cannot keep the interrupted CLI running.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
	}
	scanned := map[string]bool{}
	for _, path := range slices.Sorted(maps.Keys(plans)) {
		p := plans[path]
		parent := filepath.Dir(path)
		err := p.withSkillParent(ctx, func(root *os.Root) error {
			if root == nil {
				return nil
			}
			realParent, err := filepath.EvalSymlinks(parent)
			if err != nil || scanned[realParent] {
				return err
			}
			entries, err := skillChildren(root, filepath.Dir(p.path))
			if err != nil {
				return err
			}
			scanned[realParent] = true
			for _, entry := range entries {
				if entry.IsDir() && (skillStageName.MatchString(entry.Name()) || legacySkillStageName.MatchString(entry.Name())) {
					stage := filepath.Join(realParent, entry.Name())
					result.Notices = append(result.Notices, cli.Notice{
						Code:    "skill_stage_kept",
						Message: fmt.Sprintf("Kept skill staging directory %s. Check it for personal files before deleting it.", stage),
					})
				}
			}
			return nil
		})
		if err != nil {
			result.Notices = append(result.Notices, cli.Notice{
				Code:    "skill_stage_scan_failed",
				Message: fmt.Sprintf("Could not check %s for retained staging directories: %v. Inspect that directory for personal files.", parent, err),
			})
		}
	}
}

func skillSymlink(path string) error {
	return diagnostic.WithAdvice(fmt.Errorf("skill path contains a symlink at %s", path), "select a skill location that uses regular directories and files")
}

// skillCleanupError preserves the legacy JSON wording while showing the cause first.
func skillCleanupError(operation, path string, cause error) error {
	remedy := fmt.Sprintf("delete %s manually", path)
	return &skillCleanupFailure{
		error: fmt.Errorf("%s; %s: %w", operation, remedy, cause),
		text:  diagnostic.Textf("%s: %v\n%s", operation, cause, remedy),
	}
}

type skillCleanupFailure struct {
	error
	text string
}

func (e *skillCleanupFailure) TextMessage() string { return e.text }
func (e *skillCleanupFailure) Unwrap() error       { return e.error }

func scopeFlag(invocation cli.Invocation) string {
	if invocation.SkillProject {
		return " --project"
	}
	return ""
}

func (item skillItem) summary(agents string, preview bool) string {
	var message strings.Builder
	label := item.Status
	if preview {
		switch label {
		case "installed":
			label = "Would install"
		case "updated":
			label = "Would update"
		case "partially removed":
			label = "Would partially remove"
		case "removed":
			label = "Would remove"
		}
	}
	if item.Remedy != "" && item.Status != "blocked" {
		label = "setup blocked"
	}
	message.WriteString(diagnostic.Textf("%s: %s (%s)", agents, label, item.Path))
	if item.Status != "failed" {
		for _, action := range []string{"create", "write", "adopt", "replace", "remove", "keep", "keep receipt", "keep directory", "keep unreadable"} {
			var names []string
			for _, file := range item.Files {
				kind := file.Action
				if file.Unreadable {
					kind = "keep unreadable"
				} else if kind == "keep" && strings.HasSuffix(file.Path, "/") {
					kind = "keep directory"
				} else if kind == "keep" && file.Owned && file.Path == skillReceipt {
					kind = "keep receipt"
				}
				if kind == action {
					names = append(names, file.Path)
				}
			}
			if len(names) > 0 {
				verb := map[string]string{"create": "created", "keep directory": "kept directories", "keep receipt": "kept receipt", "keep unreadable": "kept (unreadable)", "write": "wrote", "adopt": "adopted", "replace": "replaced", "remove": "removed", "keep": "kept (user files)"}[action]
				if preview && !strings.HasPrefix(action, "keep") {
					verb = "Would " + action
				}
				if label == verb {
					message.WriteString(diagnostic.Textf(" — %s", strings.Join(names, ", ")))
				} else {
					message.WriteString(diagnostic.Textf(" — %s %s", verb, strings.Join(names, ", ")))
				}
			}
		}
	}
	if item.textRemedy != "" {
		return diagnostic.Textf("%s: ", agents) + item.textRemedy + "\n"
	}
	if item.Remedy != "" {
		message.WriteString(diagnostic.Textf(" — %s", item.Remedy))
	}
	if item.NextCommand != "" {
		if item.Status == "incomplete" || item.Status == "outdated" {
			message.WriteString(" — To finish setup, run " + item.NextCommand)
		} else {
			message.WriteString(" — To replace your edits, run " + item.NextCommand)
		}
	}
	message.WriteByte('\n')
	return message.String()
}

// Summarize the changed span after trimming the unchanged leading and trailing lines.
func skillDiffSummary(old, next string) string {
	before := slices.Collect(strings.Lines(old))
	after := slices.Collect(strings.Lines(next))
	line := 1
	for len(before) > 0 && len(after) > 0 && before[0] == after[0] {
		line++
		before, after = before[1:], after[1:]
	}
	for len(before) > 0 && len(after) > 0 && before[len(before)-1] == after[len(after)-1] {
		before, after = before[:len(before)-1], after[:len(after)-1]
	}
	return fmt.Sprintf("Changed span at line %d (installed lines: %d, bundled lines: %d).", line, len(before), len(after))
}
