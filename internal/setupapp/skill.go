package setupapp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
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
		root, err := os.OpenRoot(".")
		if err != nil {
			return cli.Result{}, err
		}
		prefix, _, err := realize.GitProjectPrefix(ctx, root)
		root.Close()
		if err != nil {
			return cli.Result{}, err
		}
		base, err = os.Getwd()
		if err != nil {
			return cli.Result{}, err
		}
		if prefix != "" {
			base, err = filepath.EvalSymlinks(base)
			if err != nil {
				return cli.Result{}, err
			}
			for range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
				base = filepath.Dir(base)
			}
		}
		if len(agents) == 0 {
			configured, err := setup.Configured(base)
			if err != nil {
				return cli.Result{}, err
			}
			if configured {
				stored, err := setup.Stored(base)
				if err != nil {
					return cli.Result{}, err
				}
				agents = stored.Agents
				if agents == nil {
					agents = []string{}
				}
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
	markdown, reference := cli.BundledSkill(version), cli.SkillCLIReference()
	for _, agent := range agents {
		directory, override := skillLocation(agent, invocation.SkillProject)
		root := base
		if override != "" {
			root, directory = override, "skills"
		}
		if directory == "" || root == "" {
			result.Notices = append(result.Notices, cli.Notice{Code: "skill_path_unknown", Message: fmt.Sprintf("Skipped %s because its skill directory could not be determined.", agent)})
			continue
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
				return result, fmt.Errorf("%s skill at %s: %w", agent, path, err)
			}
			results[path] = status
		}
		if status == "foreign" && invocation.Subcommand == "setup" {
			result.ExitCode = cli.ExitConflict
		}
		items = append(items, skillItem{Agent: agent, Path: path, Status: status})
		fmt.Fprintf(&message, "%s: %s (%s)\n", agent, status, path)
	}
	if len(items) == 0 {
		message.WriteString("No agent skill directories selected.\n")
	}
	if invocation.DryRun {
		message.WriteString("Dry run.\n")
	}
	result.Message = strings.TrimSuffix(message.String(), "\n")
	result.Value = map[string]any{"agents": items, "dryRun": invocation.DryRun}
	return result, nil
}

func manageSkill(base, path string, invocation cli.Invocation, markdown, reference string) (string, error) {
	root, err := os.OpenRoot(base)
	// A configured agent home may not exist until its first setup.
	if errors.Is(err, os.ErrNotExist) {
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
		return "", err
	}
	defer root.Close()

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
			if !invocation.SkillForce {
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
			return "removed", root.RemoveAll(path)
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
	if !info.IsDir() {
		return "foreign", nil
	}
	installed, err := root.OpenRoot(path)
	if err != nil {
		return "", err
	}
	defer installed.Close()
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

func writeSkill(root *os.Root, path, status, markdown, reference string) error {
	// Stage both files before replacing a copy.
	parent := filepath.Dir(path)
	if err := root.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stage := filepath.Join(parent, ".acr-"+rand.Text())
	if err := root.Mkdir(stage, 0o700); err != nil {
		return err
	}
	keepBackup := false
	defer func() {
		if !keepBackup {
			root.RemoveAll(stage)
		}
	}()
	payload := filepath.Join(stage, "new")
	if err := root.MkdirAll(filepath.Join(payload, "references"), 0o755); err != nil {
		return err
	}
	if err := root.WriteFile(filepath.Join(payload, "SKILL.md"), []byte(markdown), 0o644); err != nil {
		return err
	}
	if err := root.WriteFile(filepath.Join(payload, "references", "cli.md"), []byte(reference), 0o644); err != nil {
		return err
	}
	current, err := inspectSkill(root, path, markdown, reference)
	if err != nil {
		return err
	}
	if current != status {
		return errors.New("skill changed during setup; retry")
	}
	if status == "missing" {
		return root.Rename(payload, path)
	}
	backup := filepath.Join(stage, "previous")
	if err := root.Rename(path, backup); err != nil {
		return err
	}
	if err := root.Rename(payload, path); err != nil {
		if restoreErr := root.Rename(backup, path); restoreErr != nil {
			keepBackup = true
			return errors.Join(err, fmt.Errorf("restore previous skill from %s: %w", filepath.Join(root.Name(), backup), restoreErr))
		}
		return err
	}
	return nil
}
