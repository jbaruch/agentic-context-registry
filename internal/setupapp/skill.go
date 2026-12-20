package setupapp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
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
	Agent  string `json:"agent"`
	Path   string `json:"path"`
	Status string `json:"status"`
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
func RunSkill(ctx context.Context, invocation cli.Invocation, host setup.Host, version string) (cli.Result, error) {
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
	results := make(map[string]string)
	result := cli.Result{}
	var message strings.Builder
	finish := func() {
		if len(items) == 0 {
			message.WriteString("No agent skill directories selected.\n")
		}
		if invocation.DryRun {
			message.WriteString("Dry run.\n")
		}
		result.Message = strings.TrimSuffix(message.String(), "\n")
		result.Value = map[string]any{"agents": items, "dryRun": invocation.DryRun}
	}
	markdown, reference := cli.BundledSkill(version), cli.SkillCLIReference()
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
		status, seen := results[path]
		if !seen {
			status, err = manageSkill(root, filepath.Join(directory, "acr"), invocation, markdown, reference)
			if err != nil {
				items = append(items, skillItem{Agent: agent, Path: path, Status: "failed"})
				message.WriteString(diagnostic.Textf("%s: failed (%s)\n", agent, path))
				finish()
				err = diagnostic.WithContext(fmt.Sprintf("%s skill at %s", agent, path), err)
				if advice := diagnostic.AdviceText(err); advice != "" {
					return result, cli.NewActionableError(cli.Error{Message: err.Error(), TextMessage: advice, Cause: err})
				}
				return result, err
			}
			results[path] = status
		}
		if status == "foreign" && invocation.Subcommand == "setup" {
			result.ExitCode = cli.ExitConflict
		}
		items = append(items, skillItem{Agent: agent, Path: path, Status: status})
		message.WriteString(diagnostic.Textf("%s: %s (%s)\n", agent, status, path))
		if status == "foreign" && invocation.Subcommand == "setup" {
			message.WriteString("Move the existing entry aside and retry setup.\n")
		}
	}
	finish()
	return result, nil
}

func manageSkill(base, path string, invocation cli.Invocation, markdown, reference string) (string, error) {
	// OpenRoot follows the user agent directory link once and pins its target.
	root, err := os.OpenRoot(base)
	// A configured agent home may not exist until its first setup.
	if errors.Is(err, os.ErrNotExist) {
		if info, statErr := os.Lstat(base); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", diagnostic.WithAdvice(err, fmt.Sprintf("repair the symlink at %s so it points to an existing directory", base))
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
		if invocation.Subcommand != "setup" {
			return "missing", nil
		}
		if invocation.DryRun {
			return "installed", nil
		}
		if err := os.MkdirAll(base, 0o755); err != nil {
			return "", err
		}
		root, err = os.OpenRoot(base)
	}
	if err != nil {
		return "", diagnostic.WithAdvice(err, fmt.Sprintf("ensure %s points to an accessible directory", base))
	}
	defer root.Close()

	parent := filepath.Dir(path)
	info, err := root.Lstat(parent)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", skillSymlink(filepath.Join(base, parent))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Project paths still have to resolve within the project root.
		if agentDir := filepath.Dir(parent); agentDir != "." {
			if info, statErr := root.Lstat(agentDir); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
				return "", diagnostic.WithAdvice(err, fmt.Sprintf("replace the symlink at %s with a directory inside the project", filepath.Join(base, agentDir)))
			}
		}
		return "", err
	}

	status, err := inspectSkill(root, path, markdown, reference)
	if err != nil {
		return "", err
	}
	switch invocation.Subcommand {
	case "setup":
		switch status {
		case "current":
			return "unchanged", nil
		case "foreign":
			// --force replaces only a directory, never a file named acr.
			info, err := root.Lstat(path)
			if err != nil {
				return "", err
			}
			if !invocation.SkillForce || !info.IsDir() {
				return status, nil
			}
		}
		action := "updated"
		if status == "missing" {
			action = "installed"
		}
		if invocation.DryRun {
			return action, nil
		}
		return action, writeSkill(root, path, status, markdown, reference)
	case "remove":
		if status == "current" || status == "outdated" {
			if invocation.DryRun {
				return "removed", nil
			}
			aside, err := retireSkill(root, path, status, markdown, reference)
			if err != nil {
				return "", err
			}
			if err := root.RemoveAll(aside); err != nil {
				return "", skillCleanupError("delete the removed skill", filepath.Join(root.Name(), aside), err)
			}
			return "removed", nil
		}
	}
	return status, nil
}

func inspectSkill(root *os.Root, path, markdown, reference string) (string, error) {
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "missing", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", skillSymlink(filepath.Join(root.Name(), path))
	}
	if !info.IsDir() {
		return "foreign", nil
	}
	installed, err := root.OpenRoot(path)
	if err != nil {
		return "", err
	}
	defer installed.Close()
	if err := fs.WalkDir(installed.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type()&os.ModeSymlink != 0 {
			return skillSymlink(filepath.Join(root.Name(), path, filepath.FromSlash(name)))
		}
		return err
	}); err != nil {
		return "", err
	}
	info, err = installed.Lstat("SKILL.md")
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return "foreign", nil
	}
	if err != nil {
		return "", err
	}
	body, err := installed.ReadFile("SKILL.md")
	if err != nil {
		return "", err
	}
	fields, _, _ := adapter.ParseFrontmatter(body, "SKILL.md")
	metadata, _ := fields["metadata"].(map[string]any)
	if metadata["generated-by"] != "acr" {
		return "foreign", nil
	}
	// The rendered entry point includes the version, so exact comparison
	// checks both the version and the skill's text.
	if string(body) != markdown {
		return "outdated", nil
	}
	for _, name := range []string{"references", "references/cli.md"} {
		info, err := installed.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return "outdated", nil
		}
		if err != nil {
			return "", err
		}
		if name == "references" && !info.IsDir() || name != "references" && !info.Mode().IsRegular() {
			return "outdated", nil
		}
	}
	body, err = installed.ReadFile("references/cli.md")
	if err != nil {
		return "", err
	}
	if string(body) != reference {
		return "outdated", nil
	}
	return "current", nil
}

func skillSymlink(path string) error {
	return diagnostic.WithAdvice(fmt.Errorf("skill path contains a symlink at %s", path), "move the symlink aside to use this skill location")
}

// retireSkill moves the copy at path aside within its directory and verifies
// that the moved copy is still a directory with the inspected status, so a
// concurrent replacement is restored rather than deleted or overwritten.
func retireSkill(root *os.Root, path, status, markdown, reference string) (string, error) {
	aside := filepath.Join(filepath.Dir(path), ".acr-"+rand.Text())
	if err := root.Rename(path, aside); err != nil {
		return "", err
	}
	info, err := root.Lstat(aside)
	if err == nil && !info.IsDir() {
		err = errors.New("skill is not a directory")
	}
	if err == nil {
		var current string
		current, err = inspectSkill(root, aside, markdown, reference)
		if err == nil && current != status {
			err = diagnostic.WithAdvice(errors.New("skill changed during the operation"), "retry")
		}
	}
	if err != nil {
		if restoreErr := root.Rename(aside, path); restoreErr != nil {
			return "", errors.Join(err, fmt.Errorf("restore skill from %s: %w", filepath.Join(root.Name(), aside), restoreErr))
		}
		return "", err
	}
	return aside, nil
}

func writeSkill(root *os.Root, path, status, markdown, reference string) (err error) {
	// Stage both files before replacing a copy.
	parent := filepath.Dir(path)
	if err := root.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	payload := filepath.Join(parent, ".acr-"+rand.Text())
	if err := root.Mkdir(payload, 0o755); err != nil {
		return err
	}
	defer func() {
		// The payload is gone once it replaces the copy.
		if removeErr := root.RemoveAll(payload); removeErr != nil {
			err = errors.Join(err, skillCleanupError("delete staged skill", filepath.Join(root.Name(), payload), removeErr))
		}
	}()
	if err := root.Mkdir(filepath.Join(payload, "references"), 0o755); err != nil {
		return err
	}
	if err := root.WriteFile(filepath.Join(payload, "SKILL.md"), []byte(markdown), 0o644); err != nil {
		return err
	}
	if err := root.WriteFile(filepath.Join(payload, "references", "cli.md"), []byte(reference), 0o644); err != nil {
		return err
	}
	if status == "missing" {
		return root.Rename(payload, path)
	}
	backup, err := retireSkill(root, path, status, markdown, reference)
	if err != nil {
		return err
	}
	if err := root.Rename(payload, path); err != nil {
		if restoreErr := root.Rename(backup, path); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore previous skill from %s: %w", filepath.Join(root.Name(), backup), restoreErr))
		}
		return err
	}
	if err := root.RemoveAll(backup); err != nil {
		return skillCleanupError("delete the previous skill", filepath.Join(root.Name(), backup), err)
	}
	return nil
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
