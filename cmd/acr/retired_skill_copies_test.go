package main

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// retiredLayoutProject commits a tracked realization of agents, then rewrites
// the commit the way an earlier release wrote it: every .claude/skills file
// also in tree, recorded for adapter, and sharedSkills as given. edit changes
// the committed copies' bytes but not their record. It returns a fresh clone.
func retiredLayoutProject(t *testing.T, agents []string, tree, adapter, version string, sharedSkills, edit bool) *journeyProject {
	t.Helper()
	project := newGitJourneyProject(t)
	t.Setenv("GROK_HOME", t.TempDir())
	t.Setenv("CURSOR_USER_DATA_DIR", t.TempDir())
	project.github = newJourneyGitHub(t)
	pkg := newJourneyPackageFrom(t, "example/skills", "1.0.0", []journeyFile{
		{path: "agent-plugin.yaml", body: "schemaVersion: 1\nname: example/skills\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/skills\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n"},
		{path: "skills/review/SKILL.md", body: "---\nname: review\ndescription: Review a change.\n---\nReview.\n"},
		{path: "skills/review/references/notes.md", body: "Notes.\n"},
	})
	project.github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	args := []string{"init", "--track", "--freshness", "none", "--non-interactive"}
	for _, agent := range agents {
		args = append(args, "--agent", agent)
	}
	project.run(0, args...)
	project.run(0, "install", pkg.source, "--non-interactive")

	state := loadJourneyState(t, project)
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range ledger.Targets {
		rest, found := strings.CutPrefix(target.Path, ".claude/skills/")
		if !found {
			continue
		}
		body := readProjectText(t, project.root, target.Path)
		target.Path = tree + "/" + rest
		target.Entries[0].Adapter, target.Entries[0].AdapterVersion = adapter, version
		if adapter == "coordinator" {
			target.Owner = realize.OwnerCoordinator
		}
		ledger.Targets = append(ledger.Targets, target)
		if edit {
			body += "Edited.\n"
		}
		writeProjectText(t, project.root, target.Path, body)
	}
	if state.Lock.Realization, err = realize.EncodeLedger(ledger); err != nil {
		t.Fatal(err)
	}
	state.Project.SharedSkills = sharedSkills
	if err := dependency.WriteState(project.root, state); err != nil {
		t.Fatal(err)
	}
	runDocsGit(t, project.root, "add", "-f", ".")
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "-qm", "Realize with the earlier layout")
	return cloneJourneyProject(t, project)
}

func cloneJourneyProject(t *testing.T, project *journeyProject) *journeyProject {
	t.Helper()
	clone := *project
	clone.root = filepath.Join(t.TempDir(), "clone")
	runDocsGit(t, project.root, "clone", "-q", ".", clone.root)
	return &clone
}

// The new layout's first check reports the deletion, realize and install
// make it, and the commit of it leaves a clone that is current.
func assertRetiredCopiesRemoved(t *testing.T, project *journeyProject, tree string) {
	t.Helper()
	copy := tree + "/acr__example__skills__review/SKILL.md"
	if check := project.run(cli.ExitChanges, "check"); !strings.Contains(check.output(), copy) {
		t.Fatalf("check did not report the retired copy:\n%s", check.output())
	}
	if realized := project.run(0, "realize"); !strings.Contains(realized.stderr, "Removed generated files this project no longer needs from "+tree+" (") || strings.Contains(realized.stderr, copy) {
		t.Fatalf("realize did not say it removed the retired copy:\n%s", realized.output())
	}
	project.run(0, "check")
	project.run(0, "install", "--non-interactive")
	for _, name := range []string{copy, tree + "/acr__example__skills__review/references/notes.md"} {
		if _, err := os.Lstat(filepath.Join(project.root, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", name, err)
		}
	}
	status := runDocsGit(t, project.root, "status", "--porcelain")
	if !strings.Contains(status, " D "+copy+"\n") || !strings.Contains(status, " M "+dependency.LockFilename+"\n") || strings.Contains(status, "A ") {
		t.Fatalf("want unstaged deletions and the lock, got:\n%s", status)
	}
	runDocsGit(t, project.root, "add", "-A")
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "-qm", "Remove retired skill copies")
	second := cloneJourneyProject(t, project)
	second.run(0, "check")
	second.run(0, "realize")
	second.run(0, "install", "--non-interactive")
	if status := runDocsGit(t, second.root, "status", "--porcelain"); status != "" {
		t.Fatalf("a clone after the commit changed the tree:\n%s", status)
	}
}

// A tracked project committed with skill copies the new layout no longer
// writes upgrades without a refusal: ACR deletes the copies its ledger
// records and leaves the deletion for the user to stage.
func TestTrackedUpgradeRemovesRetiredSkillCopies(t *testing.T) {
	for _, agents := range [][]string{
		{"claude-code", "cursor"},
		{"claude-code", "cursor", "grok"},
		{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"},
	} {
		t.Run(strings.Join(agents, "+"), func(t *testing.T) {
			project := retiredLayoutProject(t, agents, ".cursor/skills", "cursor", "1.1.2", false, false)
			assertRetiredCopiesRemoved(t, project, ".cursor/skills")
		})
	}
}

// A copy edited since it was recorded is not ACR's to delete.
func TestTrackedUpgradeKeepsEditedSkillCopy(t *testing.T) {
	project := retiredLayoutProject(t, []string{"claude-code", "cursor"}, ".cursor/skills", "cursor", "1.1.2", false, true)
	copy := ".cursor/skills/acr__example__skills__review/SKILL.md"
	before := readProjectText(t, project.root, copy)
	for _, command := range []string{"check", "realize"} {
		if run := project.run(cli.ExitConflict, command); !strings.Contains(run.stderr, "refusing to remove modified managed output: "+copy) {
			t.Fatalf("%s did not name the edited copy:\n%s", command, run.output())
		}
	}
	if readProjectText(t, project.root, copy) != before {
		t.Fatal("realize changed the edited copy")
	}
	if status := runDocsGit(t, project.root, "status", "--porcelain"); status != "" {
		t.Fatalf("a refused realize changed the tree:\n%s", status)
	}
	// The advice works: once the edited copies are gone, the rest is cleaned up.
	for _, name := range []string{copy, path.Dir(copy) + "/references/notes.md"} {
		if err := os.Remove(filepath.Join(project.root, name)); err != nil {
			t.Fatal(err)
		}
	}
	project.run(0, "realize")
	project.run(0, "check")
}

// The first realize that turns sharedSkills off deletes the shared copies
// Antigravity and Grok would otherwise load beside the new ones.
func TestTrackedSharedSkillsFlipRemovesSharedCopies(t *testing.T) {
	project := retiredLayoutProject(t, []string{"antigravity", "claude-code", "grok"}, realize.SharedSurfaceRoot, "coordinator", "4", true, false)
	assertRetiredCopiesRemoved(t, project, realize.SharedSurfaceRoot)
	if loadJourneyState(t, project).Project.SharedSkills {
		t.Fatal("realize kept sharedSkills on")
	}
}

// Without track_realized ACR leaves tracked files alone. The one command it
// prints must be enough, whatever files the skill has.
func TestUntrackedUpgradeCommandClearsRetiredSkill(t *testing.T) {
	project := retiredLayoutProject(t, []string{"claude-code", "cursor"}, ".cursor/skills", "cursor", "1.1.2", false, false)
	state := loadJourneyState(t, project)
	state.Project.TrackRealized = false
	if err := dependency.WriteState(project.root, state); err != nil {
		t.Fatal(err)
	}
	folder := ".cursor/skills/acr__example__skills__review"
	refused := project.run(cli.ExitOperational, "check").stderr
	start, end := strings.Index(refused, "git -C "), strings.Index(refused, " && acr realize")
	if start < 0 || end < start || !strings.Contains(refused, folder+". Nothing was changed.") {
		t.Fatalf("check did not print the command:\n%s", refused)
	}
	if output, err := exec.Command("sh", "-c", refused[start:end]).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", refused[start:end], err, output)
	}
	project.run(0, "realize")
	project.run(0, "check")
	if _, err := os.Lstat(filepath.Join(project.root, folder, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("the old copy remains: %v", err)
	}
}

// Codex reads the shared folder once sharedSkills is on, so its earlier native
// copies retire although neither Cursor nor Grok would load them.
func TestTrackedUpgradeRetiresCodexCopiesForSharedSkills(t *testing.T) {
	for _, agents := range [][]string{{"codex"}, {"claude-code", "codex"}} {
		t.Run(strings.Join(agents, "+"), func(t *testing.T) {
			project := newGitJourneyProject(t)
			args := []string{"init", "--track", "--freshness", "none", "--non-interactive"}
			for _, agent := range agents {
				args = append(args, "--agent", agent)
			}
			project.run(0, args...)
			dir := t.TempDir()
			writeProjectText(t, dir, "agent-plugin.yaml", "schemaVersion: 1\nname: example/skills\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/skills\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n")
			writeProjectText(t, dir, "skills/review/SKILL.md", "---\nname: review\ndescription: Review a change.\n---\nReview.\n")
			writeProjectText(t, dir, "skills/review/references/notes.md", "Notes.\n")
			project.run(0, "install", "file:"+dir, "--non-interactive")
			state := loadJourneyState(t, project)
			state.Project.SharedSkills = true
			if err := dependency.WriteState(project.root, state); err != nil {
				t.Fatal(err)
			}
			runDocsGit(t, project.root, "add", "-f", ".")
			project.run(cli.ExitChanges, "check")
			project.run(0, "realize")
			project.run(0, "check")
			for _, name := range []string{"SKILL.md", "references/notes.md"} {
				if _, err := os.Lstat(filepath.Join(project.root, ".codex/skills/acr__example__skills__review", name)); !os.IsNotExist(err) {
					t.Fatalf("the old Codex copy of %s remains: %v", name, err)
				}
				if _, err := os.Lstat(filepath.Join(project.root, ".agents/skills/acr__example__skills__review", name)); err != nil {
					t.Fatalf("Codex lost %s: %v", name, err)
				}
			}
		})
	}
}

// Files other than skills retire too: a Cursor rule that moves to AGENTS.md
// when another agent joins, and a file a changed package no longer ships.
func TestTrackedProjectRetiresOtherGeneratedFiles(t *testing.T) {
	project := newGitJourneyProject(t)
	project.run(0, "init", "--track", "--freshness", "none", "--non-interactive", "--agent", "cursor")
	dir := t.TempDir()
	writeProjectText(t, dir, "agent-plugin.yaml", "schemaVersion: 1\nname: example/tools\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/tools\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n  rules:\n    - id: gofiles\n      path: rules/gofiles.md\n      activation:\n        mode: paths\n        paths:\n          - \"**/*.go\"\n")
	writeProjectText(t, dir, "rules/gofiles.md", "# Go\n\nRun gofmt.\n")
	writeProjectText(t, dir, "skills/review/SKILL.md", "---\nname: review\ndescription: Review a change.\n---\nReview.\n")
	writeProjectText(t, dir, "skills/review/references/old.md", "Old.\n")
	project.run(0, "install", "file:"+dir, "--non-interactive")
	gone := func(name string) {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(project.root, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", name, err)
		}
	}
	const rule, reference = ".cursor/rules/acr__example__tools__gofiles.mdc", ".cursor/skills/acr__example__tools__review/references/old.md"
	readProjectText(t, project.root, rule)
	readProjectText(t, project.root, reference)
	runDocsGit(t, project.root, "add", "-f", ".")

	if err := os.Remove(filepath.Join(dir, "skills/review/references/old.md")); err != nil {
		t.Fatal(err)
	}
	project.run(0, "install", "file:"+dir, "--non-interactive")
	gone(reference)
	project.run(0, "check")

	project.run(0, "init", "--non-interactive", "--agent", "claude-code", "--agent", "cursor")
	project.run(0, "realize")
	gone(rule)
	project.run(0, "check")
}

// Dropping an agent releases its committed files instead of deleting some.
func TestTrackedProjectKeepsDroppedAgentFiles(t *testing.T) {
	project := newGitJourneyProject(t)
	project.run(0, "init", "--track", "--freshness", "none", "--non-interactive", "--agent", "claude-code", "--agent", "codex")
	dir := t.TempDir()
	writeProjectText(t, dir, "agent-plugin.yaml", "schemaVersion: 1\nname: example/skills\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/skills\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n")
	writeProjectText(t, dir, "skills/review/SKILL.md", "---\nname: review\ndescription: Review a change.\n---\nReview.\n")
	project.run(0, "install", "file:"+dir, "--non-interactive")
	const skill = ".codex/skills/acr__example__skills__review/SKILL.md"
	readProjectText(t, project.root, skill)
	runDocsGit(t, project.root, "add", "-f", ".")
	project.run(0, "init", "--non-interactive", "--agent", "claude-code")
	project.run(0, "realize")
	readProjectText(t, project.root, skill)
	project.run(0, "check")
}

// CLAUDE.md and AGENTS.md that hold only ACR's text go with the agent or
// package that needed them, in one run. The user's text always stays.
func TestTrackedProjectRemovesEmptiedInstructionFiles(t *testing.T) {
	for _, test := range []struct {
		name, note   string
		agents, keep []string
		gone         []string
	}{
		{name: "both files", agents: []string{"claude-code", "cursor"}, keep: []string{"cursor"}, gone: []string{"CLAUDE.md", "AGENTS.md"}},
		{name: "rules stay for the others", agents: []string{"claude-code", "antigravity", "grok"}, keep: []string{"antigravity", "grok"}, gone: []string{"CLAUDE.md"}},
		{name: "own text", note: "# Mine\n\nKeep this.\n", agents: []string{"claude-code", "cursor"}, keep: []string{"cursor"}},
		{name: "uninstall", agents: []string{"claude-code", "codex"}, gone: []string{"CLAUDE.md", "AGENTS.md"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := newGitJourneyProject(t)
			if test.note != "" {
				writeProjectText(t, project.root, "CLAUDE.md", test.note)
			}
			choose := func(ids []string) []string {
				args := []string{"init", "--non-interactive"}
				for _, id := range ids {
					args = append(args, "--agent", id)
				}
				return args
			}
			project.run(0, append(choose(test.agents), "--track", "--freshness", "none")...)
			dir := t.TempDir()
			writeProjectText(t, dir, "agent-plugin.yaml", "schemaVersion: 1\nname: example/rules\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/rules\nartifacts:\n  rules:\n    - id: house\n      path: rules/house.md\n      activation:\n        mode: always\n")
			writeProjectText(t, dir, "rules/house.md", "# House\n\nBe brief.\n")
			project.run(0, "install", "file:"+dir, "--non-interactive")
			runDocsGit(t, project.root, "add", "-f", ".")
			if test.keep == nil {
				project.run(0, "uninstall", "example/rules")
				project.run(0, "verify")
			} else {
				project.run(0, choose(test.keep)...)
				project.run(0, "realize")
			}
			project.run(0, "check")
			for _, name := range test.gone {
				if _, err := os.Lstat(filepath.Join(project.root, name)); !os.IsNotExist(err) {
					t.Fatalf("%s remains: %v", name, err)
				}
			}
			if test.note != "" {
				if got := readProjectText(t, project.root, "CLAUDE.md"); !strings.HasPrefix(got, test.note) || strings.Contains(got, "acr:begin") {
					t.Fatalf("CLAUDE.md = %q", got)
				}
			}
		})
	}
}
