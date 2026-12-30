package main

import (
	"os"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

const initProjectProse = "# Project instructions\r\n\r\nUse the local guide.  "
const initClaudeWrapper = "# Claude instructions\n\n@AGENTS.md\n"

func initInstructionsFixture(t *testing.T) *journeyProject {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	project := newGitJourneyProject(t)
	writeProjectText(t, project.root, ".gitignore", "/.agents/*\n!/.agents/.gitignore\n!/.agents/registry.lock\n")
	writeProjectText(t, project.root, "AGENTS.md", initProjectProse)
	writeProjectText(t, project.root, "CLAUDE.md", initClaudeWrapper)
	journeyGit(t, project.root, "add", "--", ".gitignore", "AGENTS.md", "CLAUDE.md")
	pkg := newJourneySmallPackage(t, "local/coding-policy", "1.0.0")
	source, _ := journeyPublisher(t, pkg)
	project.run(0, "install", "file:"+source, "--agent", "claude-code", "--agent", "codex", "--freshness", "none", "--non-interactive")
	host := readProjectFile(t, project, "AGENTS.md")
	if !strings.HasPrefix(host, initProjectProse) || strings.Count(host, "<!-- acr:begin ") != 1 {
		t.Fatalf("expected one managed block after the project prose, got %q", host)
	}
	journeyGit(t, project.root, "add", "--", "AGENTS.md", "agents.yaml", ".agents/.gitignore", ".agents/registry.lock")
	journeyGit(t, project.root, "commit", "-qm", "Record tracked instruction hosts")
	return project
}

func TestInitMigratesProjectInstructions(t *testing.T) {
	project := initInstructionsFixture(t)
	agentsBefore := readProjectFile(t, project, "AGENTS.md")
	indexBefore := journeyGit(t, project.root, "ls-files", "--stage")
	before := project.snapshot()
	preview := project.run(0, "init", "--non-interactive", "--dry-run")
	if !strings.Contains(preview.stdout, "Would copy project instructions into AGENTS.source.md") ||
		!strings.Contains(preview.stdout, "git rm --cached -- AGENTS.md CLAUDE.md") {
		t.Fatal(preview.stdout)
	}
	project.assertUnchanged(before, "init dry-run")

	run := project.run(0, "init", "--non-interactive")
	for _, step := range []string{
		"git rm --cached -- AGENTS.md CLAUDE.md", "rm -f -- AGENTS.md CLAUDE.md", "\n  acr install --project '" + project.root + "'\n",
		"git add -- agents.yaml AGENTS.source.md .agents/.gitignore .agents/registry.lock", "git commit",
	} {
		if !strings.Contains(run.stdout, step) {
			t.Fatalf("missing %q in %s", step, run.stdout)
		}
	}
	if got := readProjectFile(t, project, "AGENTS.source.md"); got != initProjectProse {
		t.Fatalf("source = %q, want %q", got, initProjectProse)
	}
	if readProjectFile(t, project, "AGENTS.md") != agentsBefore ||
		readProjectFile(t, project, "CLAUDE.md") != initClaudeWrapper ||
		journeyGit(t, project.root, "ls-files", "--stage") != indexBefore {
		t.Fatal("init changed a host or the Git index")
	}

	journeyGit(t, project.root, "rm", "--cached", "--", "AGENTS.md", "CLAUDE.md")
	for _, host := range []string{"AGENTS.md", "CLAUDE.md"} {
		if err := os.Remove(project.path(host)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(project.path(".agents/registry.lock")); err != nil {
		t.Fatal(err)
	}
	project.run(0, "install")
	journeyGit(t, project.root, "add", "--", "agents.yaml", "AGENTS.source.md", ".agents/.gitignore", ".agents/registry.lock")
	journeyGit(t, project.root, "commit", "-qm", "Record project instruction source")
	project.run(0, "realize")
	agents := readProjectFile(t, project, "AGENTS.md")
	proseAt, packageAt := strings.Index(agents, strings.ReplaceAll(initProjectProse, "\r\n", "\n")), strings.Index(agents, "# local/coding-policy sibling rule")
	if proseAt < 0 || packageAt <= proseAt || !strings.Contains(readProjectFile(t, project, "CLAUDE.md"), "\n@AGENTS.md\n") {
		t.Fatalf("incorrect generated instruction hosts: %s", agents)
	}
	if status := journeyGit(t, project.root, "status", "--porcelain", "-uall"); status != "" {
		t.Fatalf("dirty worktree after realization: %s", status)
	}
}

func TestInitSkipsAmbiguousProjectInstructions(t *testing.T) {
	for _, tc := range []struct {
		name, path, content, reason string
	}{
		{"mixed Claude forwarding import", "CLAUDE.md", "Claude project prose\n@AGENTS.md\n", "project prose contains an import directive"},
		{"absolute Claude import", "CLAUDE.md", "Claude project prose\n@{root}/AGENTS.md\n", "project prose contains an import directive"},
		{"other import in AGENTS", "AGENTS.md", "Project prose\n@notes.md\n", "project prose contains an import directive"},
		{"untracked host", "CLAUDE.md", "Claude project prose\n", "untracked CLAUDE.md contains project prose"},
		{"missing tracked host", "CLAUDE.md", "", "tracked CLAUDE.md is missing from the working tree"},
		{"both hosts", "CLAUDE.md", "Claude project prose\n", "AGENTS.md and CLAUDE.md both contain project prose"},
		{"after a managed block", "AGENTS.md", "", "project prose occurs after managed blocks"},
		{"between managed blocks", "AGENTS.md", "", "project prose occurs between or after managed blocks"},
		{"invalid marker", "AGENTS.md", "# Project\n<!-- acr:begin invalid -->\n", "ambiguous ACR marker-looking line"},
		{"unowned marker", ".agents/registry.lock", "", "has no matching ledger ownership"},
		{"edited owned marker", "AGENTS.md", "", "was edited"},
		{"existing source", "AGENTS.source.md", "Existing source\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := initInstructionsFixture(t)
			content := strings.ReplaceAll(tc.content, "{root}", project.root)
			switch tc.name {
			case "after a managed block":
				content = readProjectFile(t, project, tc.path) + "More project prose\n"
			case "between managed blocks":
				id := adapter.CanonicalMarkdownBlockID(adapter.OwnerRef{Source: "vendor:local/example", ArtifactID: "guide"}, "codex")
				block := "<!-- acr:begin id=" + id + " source=vendor:local/example artifact=guide adapter=codex prefix=none -->\nGuide\n<!-- acr:end id=" + id + " -->\n"
				content = block + readProjectFile(t, project, tc.path)
			case "mixed Claude forwarding import", "absolute Claude import":
				agents := readProjectFile(t, project, "AGENTS.md")
				writeProjectText(t, project.root, "AGENTS.md", strings.TrimPrefix(agents, initProjectProse))
			case "untracked host":
				journeyGit(t, project.root, "rm", "--cached", "--", tc.path)
			case "unowned marker", "missing tracked host":
				if err := os.Remove(project.path(tc.path)); err != nil {
					t.Fatal(err)
				}
			case "edited owned marker":
				content = strings.Replace(readProjectFile(t, project, tc.path), "sibling rule", "edited rule", 1)
			}
			if content != "" {
				writeProjectText(t, project.root, tc.path, content)
			}
			before := project.snapshot()
			indexBefore := journeyGit(t, project.root, "ls-files", "--stage")
			run := project.run(0, "init", "--non-interactive", "--agent", "codex")
			if agents := loadJourneyState(t, project).Project.Agents; len(agents) != 1 || agents[0] != "codex" {
				t.Fatalf("stored agents = %v", agents)
			}
			after := project.snapshot()
			for _, host := range []string{"AGENTS.md", "CLAUDE.md"} {
				if before[host] != after[host] {
					t.Errorf("init changed %s", host)
				}
			}
			if journeyGit(t, project.root, "ls-files", "--stage") != indexBefore {
				t.Fatal("init changed the Git index")
			}
			const guide = "docs/preservation.md#migrate-project-instructions-to-a-tracked-source"
			output := run.stderr
			if tc.reason == "" {
				if readProjectFile(t, project, tc.path) != tc.content || strings.Contains(output, guide) {
					t.Fatalf("expected silent skip for existing source: %s", output)
				}
				return
			}
			assertProjectAbsent(t, project, "AGENTS.source.md")
			if !strings.Contains(output, tc.reason) || strings.Count(output, guide) != 1 {
				t.Fatalf("expected one migration notice naming %q: %s", tc.reason, output)
			}
		})
	}
}

func TestInitSkipsMigrationWithoutProjectProse(t *testing.T) {
	project := initInstructionsFixture(t)
	agents := strings.TrimPrefix(readProjectFile(t, project, "AGENTS.md"), initProjectProse)
	writeProjectText(t, project.root, "AGENTS.md", agents)
	if err := os.Remove(project.path(".agents/registry.lock")); err != nil {
		t.Fatal(err)
	}
	project.run(0, "init", "--non-interactive", "--freshness", "install")
	assertProjectAbsent(t, project, "AGENTS.source.md")
	if readProjectFile(t, project, "AGENTS.md") != agents ||
		readProjectFile(t, project, "CLAUDE.md") != initClaudeWrapper {
		t.Fatal("ordinary init changed an instruction host")
	}
}
