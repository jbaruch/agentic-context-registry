package realizeapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type fixtureLoader struct {
	root       string
	manifest   manifest.Manifest
	cleanupErr error
}

func (loader fixtureLoader) MaterializeLocked(context.Context, dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error) {
	return dependency.MaterializedPackage{Root: loader.root, Manifest: loader.manifest}, func() error { return loader.cleanupErr }, nil
}

func TestCheckReportsChangesAndPackageCleanupFailure(t *testing.T) {
	t.Parallel()

	projectRoot, packageRoot, state, value := realizationFixture(t)
	state.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	loader := fixtureLoader{root: packageRoot, manifest: value, cleanupErr: errors.New("test package cleanup failed")}
	application := &Application{service: NewService(loader)}

	_, stderr, code := runCLI(t, application, "check", "--project", projectRoot)
	if code != cli.ExitChanges || !strings.Contains(stderr, "unapplied change(s):\n") ||
		!strings.Contains(stderr, "\ntest package cleanup failed\n") {
		t.Fatalf("check exit = %d, stderr = %q", code, stderr)
	}
}

func TestApplicationCheckApplyAndPersistedSelection(t *testing.T) {
	t.Parallel()

	projectRoot, packageRoot, state, value := realizationFixture(t)
	state.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--dry-run", "--json")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"agents":["codex"]`) {
		t.Fatalf("persisted-agent dry-run exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}

	stdout, stderr, exitCode = runCLI(t, application, "check", "--project", projectRoot, "--agent", "cursor", "--json")
	if exitCode != cli.ExitChanges || stdout != "" || !strings.Contains(stderr, `"code":"realization_changes"`) ||
		!strings.Contains(stderr, "apply the reported changes") || strings.Contains(stderr, "acr realize") {
		t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	_, text, code := runCLI(t, application, "check", "--project", projectRoot, "--agent", "cursor")
	if code != cli.ExitChanges || !strings.Contains(text, "Missing generated file: AGENTS.md") ||
		!strings.Contains(text, "ownership ledger") || !strings.Contains(text, "acr realize --agent cursor --project '"+projectRoot+"'") {
		t.Fatalf("initial check exit %d: %s", code, text)
	}
	stdout, stderr, exitCode = runCLI(t, application, "realize", "--project", projectRoot, "--agent", "cursor", "--json")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"agents":["cursor"]`) {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	target := filepath.Join(projectRoot, "AGENTS.md")
	content, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(content), "# Guidance\n") {
		t.Fatalf("realized rule = %q, %v", content, err)
	}
	loaded, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(loaded.Lock.Realization)
	if err != nil || !ledgerHasTarget(ledger, "AGENTS.md") ||
		!ledgerHasTarget(ledger, ".cursor/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh") {
		t.Fatalf("persisted ledger = %#v, %v", ledger, err)
	}
	if len(loaded.Project.Agents) != 1 || loaded.Project.Agents[0] != "codex" {
		t.Fatalf("flag override mutated persisted agents = %#v", loaded.Project.Agents)
	}
	stdout, stderr, exitCode = runCLI(t, application, "check", "--project", projectRoot, "--agent", "cursor")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, "current for cursor") {
		t.Fatalf("second check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	writeFixture(t, filepath.Join(packageRoot, "rules", "guidance.md"), []byte("# Revised guidance\n"), 0644)
	_, stderr, exitCode = runCLI(t, application, "check", "--project", projectRoot, "--agent", "cursor")
	if exitCode != cli.ExitChanges || !strings.Contains(stderr, "File needs updating: AGENTS.md") ||
		!strings.Contains(stderr, "acr realize --agent cursor --project '"+projectRoot+"'") {
		t.Fatalf("changed rule check exit %d: %s", exitCode, stderr)
	}
}

func TestReadOnlyTransactionInspectionBeforeAndAfterMaterialization(t *testing.T) {
	for _, fixture := range []struct {
		name      string
		atStart   bool
		staging   bool
		wantLoads int
	}{
		{name: "pending at start", atStart: true},
		{name: "pending after preflight", wantLoads: 1},
		{name: "staging at start", atStart: true, staging: true, wantLoads: 1},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project, packageRoot, state, manifest := realizationFixture(t)
			state.Project.Agents = []string{"codex"}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			name := "pending-fixture"
			if fixture.staging {
				name = ".staging-fixture"
			}
			path := filepath.Join(".agents", ".acr-transactions", name, "manifest.json")
			const contents = `{"schemaVersion":1,"id":"pending-fixture","entries":[]}`
			write := func() { writeFixture(t, filepath.Join(project, path), []byte(contents), 0o600) }
			if fixture.atStart {
				write()
			}
			var loads int
			service := NewService(appliedChangingLoader{
				packageLoader: fixtureLoader{root: packageRoot, manifest: manifest},
				change: func() {
					loads++
					if !fixture.atStart {
						write()
					}
				},
			})
			result, err := service.Run(t.Context(), project, nil, realize.ModeDryRun)
			if loads != fixture.wantLoads {
				t.Fatalf("materialization calls = %d, want %d", loads, fixture.wantLoads)
			}
			if fixture.staging {
				notes := result.Plan.TransactionNotes
				if err != nil || len(notes) != 1 || notes[0].Code != "stale_transaction_staging" || notes[0].Path != filepath.Dir(path) {
					t.Fatalf("expected one staging note, got %+v (%v)", notes, err)
				}
			} else {
				var pending *realize.PendingTransactionError
				if !errors.As(err, &pending) || pending.ID != name || pending.Phase != realize.PendingRollback {
					t.Fatalf("expected pending transaction %q: %v", name, err)
				}
			}
			if got := readFile(t, filepath.Join(project, path)); string(got) != contents {
				t.Fatalf("read-only inspection changed journal: %s", got)
			}
		})
	}
}

func TestDryRunRetainsJournalRefusalWhenInputsDoNotValidate(t *testing.T) {
	const journal = ".agents/.acr-transactions/pending-fixture/manifest.json"
	const rollback = `{"schemaVersion":1,"id":"pending-fixture","entries":[]}`
	for _, test := range []struct {
		name, manifest, lock, code string
	}{
		{"invalid lock", rollback, "dependencies: [\n", cli.CodePendingTransaction},
		{"invalid ledger", rollback, "schemaVersion: 2\nrealization: {}\n", cli.CodePendingTransaction},
		{"unsupported journal", `{"schemaVersion":99,"id":"pending-fixture","entries":[]}`, "schemaVersion: 2\n", cli.CodeUnsupportedJournalVersion},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := t.TempDir()
			writeFixture(t, filepath.Join(project, journal), []byte(test.manifest), 0o600)
			lock := filepath.Join(project, dependency.LockFilename)
			writeFixture(t, lock, []byte(test.lock), 0o600)
			app := NewApplication(nil)
			stdout, stderr, exit := runCLI(t, app, "realize", "--project", project, "--dry-run", "--json")
			if exit != cli.ExitOperational || stdout != "" || !strings.Contains(stderr, `"code":"`+test.code+`"`) || strings.Contains(stderr, `"result":`) {
				t.Fatalf("dry-run exit = %d, stdout = %q, stderr = %q", exit, stdout, stderr)
			}
			if got := string(readFile(t, lock)); got != test.lock {
				t.Fatalf("read-only refusal changed the lock: %q", got)
			}
			if got := string(readFile(t, filepath.Join(project, journal))); got != test.manifest {
				t.Fatalf("read-only refusal changed the journal: %q", got)
			}
		})
	}
}

func ledgerHasTarget(ledger realize.Ledger, path string) bool {
	for _, target := range ledger.Targets {
		if target.Path == path {
			return true
		}
	}
	return false
}

func TestApplicationIncludesFromLinkedClaudeDirectory(t *testing.T) {
	t.Parallel()

	t.Run("exact", func(t *testing.T) {
		assertApplicationIncludesFromLinkedClaudeDirectory(t, "nested/child", "CLAUDE.md")
	})
	t.Run("case-only directory alias", func(t *testing.T) {
		assertApplicationIncludesFromLinkedClaudeDirectory(t, "Nested/Child", "CLAUDE.md")
	})
	t.Run("mixed-case importer filename", func(t *testing.T) {
		assertApplicationIncludesFromLinkedClaudeDirectory(t, "nested/child", "ClAuDe.md")
	})
}

func assertApplicationIncludesFromLinkedClaudeDirectory(t *testing.T, link, importerName string) {
	t.Helper()

	project, packageRoot, state, value := realizationFixture(t)
	state.Project.Agents = []string{"claude-code", "codex"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	importer := "nested/child/" + importerName
	unmanaged := map[string]string{
		importer:                "@../rules/style.md\n@notes.md\n",
		"nested/child/notes.md": "# Notes\n",
		"nested/rules/style.md": "# Real style\n@../../AGENTS.md\n",
		"rules/style.md":        "# Different style at the lexical path\n",
	}
	for name, contents := range unmanaged {
		writeFixture(t, filepath.Join(project, name), []byte(contents), 0o644)
	}
	writeFixture(t, filepath.Join(project, "AGENTS.md"), []byte("# Agents\n"), 0o644)
	if link != "nested/child" {
		requireApplicationCaseAlias(t, project, "nested/child", link)
	}
	if err := os.Symlink(link, filepath.Join(project, ".claude")); err != nil {
		t.Fatal(err)
	}
	if importerName != "CLAUDE.md" {
		requireApplicationCaseAlias(t, project, importer, ".claude/CLAUDE.md")
	}

	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	// The linked importer must report a missing target in its real directory.
	const style = "nested/rules/style.md"
	if err := os.Remove(filepath.Join(project, style)); err != nil {
		t.Fatal(err)
	}
	before := reverifyGuardTree(t, project)
	if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitConflict ||
		stdout != "" || !strings.Contains(stderr, "unresolved_include: "+importer+":1") ||
		!strings.Contains(stderr, style) {
		t.Fatalf("missing include exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	if !reverifyTreesEqual(before, reverifyGuardTree(t, project)) {
		t.Fatal("unresolved include changed project bytes or modes")
	}
	writeFixture(t, filepath.Join(project, style), []byte(unmanaged[style]), 0o644)

	for _, step := range []struct {
		command string
		want    int
	}{{"check", cli.ExitChanges}, {"realize", cli.ExitSuccess}, {"check", cli.ExitSuccess}} {
		stdout, stderr, code := runCLI(t, application, step.command, "--project", project)
		if code != step.want {
			t.Fatalf("%s exit = %d, want %d; stdout = %q, stderr = %q", step.command, code, step.want, stdout, stderr)
		}
	}
	for name, want := range unmanaged {
		got, err := os.ReadFile(filepath.Join(project, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want unchanged %q", name, got, err, want)
		}
	}
	if got, err := os.Readlink(filepath.Join(project, ".claude")); err != nil || got != link {
		t.Errorf(".claude link = %q, %v; want %q", got, err, link)
	}
	if content, err := os.ReadFile(filepath.Join(project, "AGENTS.md")); err != nil ||
		!bytes.HasPrefix(content, []byte("# Agents\n")) || bytes.Count(content, []byte("<!-- acr:begin")) != 1 ||
		!bytes.Contains(content, []byte("adapter=codex")) {
		t.Fatalf("AGENTS.md did not get one shared block while preserving existing content: %q, %v", content, err)
	}
	loaded, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(loaded.Lock.Realization)
	if err != nil || len(ledger.Targets) != 1 || !ledgerHasTarget(ledger, "AGENTS.md") {
		t.Fatalf("ownership ledger = %+v, %v; want only AGENTS.md", ledger.Targets, err)
	}
}

func requireApplicationCaseAlias(t *testing.T, project, stored, alias string) {
	t.Helper()
	info, err := os.Stat(filepath.Join(project, alias))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("filesystem does not resolve case-only aliases")
	}
	if err != nil {
		t.Fatal(err)
	}
	exact, err := os.Stat(filepath.Join(project, stored))
	if err != nil || !os.SameFile(info, exact) {
		t.Fatalf("case alias does not name %q: %v", stored, err)
	}
}

func TestApplicationCaseOnlyIncludeUsesObservedSpelling(t *testing.T) {
	t.Parallel()

	for _, scenario := range []string{"relative directory", "relative file", "absolute", "absolute project prefix", "target with whitespace"} {
		t.Run(scenario, func(t *testing.T) {
			parent, packageRoot, state, value := realizationFixture(t)
			parent, err := filepath.EvalSymlinks(parent)
			if err != nil {
				t.Fatal(err)
			}
			project := filepath.Join(parent, "project")
			const importer = ".claude/CLAUDE.md"
			const exact = "rules/style.md"
			writeFixture(t, filepath.Join(project, exact), []byte("# Style\n"), 0o644)
			requireApplicationCaseAlias(t, project, exact, "RULES/STYLE.md")

			token, spelling := "../RULES/style.md", exact
			switch scenario {
			case "relative file":
				token = "../rules/STYLE.md"
			case "absolute":
				token = filepath.Join(project, "RULES", "style.md")
				spelling = filepath.Join(project, exact)
			case "absolute project prefix":
				token = filepath.Join(parent, "PROJECT", exact)
				spelling = filepath.Join(project, exact)
			case "target with whitespace":
				const withSpace = "rules/style guide.md"
				writeFixture(t, filepath.Join(project, withSpace), []byte("# Style guide\n"), 0o644)
				if err := os.Symlink(withSpace, filepath.Join(project, "style-link.md")); err != nil {
					t.Fatal(err)
				}
				token = filepath.Join(parent, "PROJECT", "style-link.md")
				spelling = filepath.Join(project, withSpace)
			}
			instruction := filepath.Join(project, importer)
			writeFixture(t, instruction, []byte("@"+token+"\n"), 0o644)
			state.Project.Agents = []string{"claude-code"}
			state.Project.Freshness = "none"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			before := reverifyGuardTree(t, project)
			if scenario == "target with whitespace" {
				for _, command := range []string{"check", "realize"} {
					stdout, stderr, code := runCLI(t, application, command, "--project", project)
					if code != cli.ExitConflict || stdout != "" || !strings.Contains(stderr, importer+":1:") ||
						!strings.Contains(stderr, token) || !strings.Contains(stderr, spelling) {
						t.Fatalf("%s exit = %d, stdout = %q, stderr = %q", command, code, stdout, stderr)
					}
					if strings.Contains(stderr, "replace the import with @") || !strings.Contains(stderr, "rename or move the target") {
						t.Fatalf("unsupported target spelling got a literal replacement or no repair: %q", stderr)
					}
				}
				if !reverifyTreesEqual(before, reverifyGuardTree(t, project)) {
					t.Fatal("case-only refusal changed project bytes or modes")
				}
				return
			}
			if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitSuccess {
				t.Fatalf("case-only import exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
			if content, err := os.ReadFile(instruction); err != nil || string(content) != "@"+token+"\n" {
				t.Fatalf("importer changed: %q, %v", content, err)
			}
			loaded, err := dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			ledger, err := realize.DecodeLedger(loaded.Lock.Realization)
			if err != nil || len(ledger.Targets) != 1 || !ledgerHasTarget(ledger, exact) {
				t.Fatalf("ownership ledger = %+v, %v; want only %s", ledger.Targets, err, exact)
			}
			if stdout, stderr, code := runCLI(t, application, "check", "--project", project); code != cli.ExitSuccess {
				t.Fatalf("check exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
		})
	}
}

func TestApplicationMixedIncludeGuidance(t *testing.T) {
	t.Parallel()

	projectRoot, packageRoot, state, value := realizationFixture(t)
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("# Instructions\n@notes.md\n@notes.md\n@missing.md\n@../outside.md\n"), 0o644)
	writeFixture(t, filepath.Join(projectRoot, "notes.md"), []byte("# Notes\n"), 0o644)
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	const evidenceAndRepairs = `plan shared instruction hosts: duplicate_include: AGENTS.md:3: include "notes.md" duplicates line 2; ` +
		"invalid_include: AGENTS.md:5: include path escapes the project; " +
		`unresolved_include: AGENTS.md:4: include "missing.md" does not resolve to a regular file; ` +
		"create the missing file or any missing directories in its path, or correct or remove the unresolved import; " +
		"point the invalid import at a regular file inside the project or remove it; " +
		"resolve the conflicting managed content"

	before := reverifyGuardTree(t, projectRoot)
	for _, test := range []struct {
		name, command string
		flags         []string
	}{
		{name: "check", command: "check"},
		{name: "realize", command: "realize"},
		{name: "realize dry run", command: "realize", flags: []string{"--dry-run"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			wantMessage := evidenceAndRepairs
			if test.command == "realize" {
				wantMessage += ", then retry the original realize command"
			}
			wantMessage += ", then run 'acr check --agent codex --project '" + projectRoot + "''"
			args := append([]string{test.command, "--project", projectRoot, "--agent", "codex"}, test.flags...)
			stdout, stderr, exitCode := runCLI(t, application, args...)
			if exitCode != cli.ExitConflict || stdout != "" || stderr != "acr "+test.command+": "+strings.ReplaceAll(wantMessage, "; ", "\n")+"\n" {
				t.Errorf("text conflict exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}

			stdout, stderr, exitCode = runCLI(t, application, append(args, "--json")...)
			if exitCode != cli.ExitConflict || stdout != "" {
				t.Fatalf("JSON conflict exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			var envelope map[string]any
			if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
				t.Fatalf("decode JSON conflict: %v", err)
			}
			diagnostic, _ := envelope["error"].(map[string]any)
			if len(envelope) != 3 || envelope["ok"] != false || envelope["command"] != test.command ||
				len(diagnostic) != 2 || diagnostic["code"] != "realization_conflict" || diagnostic["message"] != wantMessage {
				t.Errorf("unexpected JSON conflict: %s", stderr)
			}
			if after := reverifyGuardTree(t, projectRoot); !reverifyTreesEqual(before, after) {
				t.Fatal("refusal changed project bytes or modes")
			}
		})
	}
}

func TestApplicationIncludeNormalizationFailures(t *testing.T) {
	t.Parallel()
	guidance := map[string]string{
		"unresolved_include": "create the missing file or any missing directories in its path, or correct or remove the unresolved import",
		"invalid_include":    "point the invalid import at a regular file inside the project or remove it",
	}
	for _, test := range []struct {
		name, token, code, reason string
	}{
		{name: "missing file", token: "rules/missing.md", code: "unresolved_include", reason: `include "rules/missing.md" does not resolve to a regular file`},
		{name: "relative missing traversal", token: "new/../rules/style.md", code: "unresolved_include", reason: "include does not resolve to a regular file"},
		{name: "absolute missing traversal", token: "{root}/new/../rules/style.md", code: "unresolved_include", reason: "include does not resolve to a regular file"},
		{name: "double leading separator missing traversal", token: "/{root}/new/../rules/style.md", code: "unresolved_include", reason: "include does not resolve to a regular file"},
		{name: "leading dot missing traversal", token: "/.{root}/new/../rules/style.md", code: "unresolved_include", reason: "include does not resolve to a regular file"},
		{name: "absolute NUL", token: "{root}/rules/\x00style.md", code: "invalid_include", reason: "include path is empty or contains NUL"},
		{name: "relative escape", token: "../outside.md", code: "invalid_include", reason: "include path escapes the project"},
		{name: "absolute escape", token: "{root}/../outside.md", code: "invalid_include", reason: "include path escapes the project"},
		{name: "double leading separator escape", token: "/{root}/../outside.md", code: "invalid_include", reason: "include path escapes the project"},
		{name: "symlink escape", token: "linked.md", code: "invalid_include", reason: "include path escapes the project"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			projectRoot, packageRoot, state, value := realizationFixture(t)
			if err := dependency.WriteState(projectRoot, state); err != nil {
				t.Fatal(err)
			}
			token := strings.ReplaceAll(test.token, "{root}", filepath.ToSlash(projectRoot))
			writeFixture(t, filepath.Join(projectRoot, "AGENTS.md"), []byte("# Instructions\n@"+token+"\n"), 0o644)
			writeFixture(t, filepath.Join(projectRoot, "rules/style.md"), []byte("# Style\n"), 0o644)
			writeFixture(t, filepath.Join(projectRoot, "../outside.md"), []byte("# Outside\n"), 0o644)
			if err := os.Symlink("../outside.md", filepath.Join(projectRoot, "linked.md")); err != nil {
				t.Fatal(err)
			}
			canonicalRoot, err := filepath.EvalSymlinks(projectRoot)
			if err != nil {
				t.Fatal(err)
			}
			before := reverifyGuardTree(t, projectRoot)
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			for _, command := range []string{"realize", "check"} {
				wantGuidance := guidance[test.code]
				if command == "realize" {
					wantGuidance += ", then retry the original realize command"
				}
				wantGuidance += ", then run 'acr check --agent codex --project '" + projectRoot + "''"
				for _, format := range []string{"text", "json"} {
					t.Run(command+"/"+format, func(t *testing.T) {
						args := []string{command, "--project", projectRoot, "--agent", "codex"}
						if format == "json" {
							args = append(args, "--json")
						}
						stdout, stderr, exitCode := runCLI(t, application, args...)
						if exitCode != cli.ExitConflict || stdout != "" {
							t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
						}
						message := stderr
						if format == "json" {
							var envelope struct {
								OK      bool   `json:"ok"`
								Command string `json:"command"`
								Error   struct {
									Code    string `json:"code"`
									Message string `json:"message"`
								} `json:"error"`
							}
							if err := json.Unmarshal([]byte(stderr), &envelope); err != nil || envelope.OK || envelope.Command != command || envelope.Error.Code != "realization_conflict" {
								t.Fatalf("JSON conflict = %q, decode error = %v", stderr, err)
							}
							message = envelope.Error.Message
						}
						for _, want := range []string{test.code + ": AGENTS.md:2: " + test.reason, wantGuidance} {
							if !strings.Contains(message, want) {
								t.Errorf("diagnostic = %q, want %q", message, want)
							}
						}
						if strings.Contains(message, "resolve the conflicting managed content") {
							t.Errorf("diagnostic includes generic guidance: %q", message)
						}
						outsideCommand := strings.Replace(message, "--project '"+projectRoot+"''", "--project PROJECT'", 1)
						for _, prefix := range []string{filepath.Dir(projectRoot), filepath.Dir(canonicalRoot)} {
							if strings.Contains(outsideCommand, filepath.ToSlash(prefix)) {
								t.Fatalf("diagnostic exposes machine prefix: %q", stderr)
							}
						}
						if after := reverifyGuardTree(t, projectRoot); !reverifyTreesEqual(before, after) {
							t.Fatalf("refusal changed project bytes or modes: before=%v, after=%v", before, after)
						}
					})
				}
			}
		})
	}
}

func TestRealizeRecreatesDeletedGeneratedMarkdown(t *testing.T) {
	t.Parallel()

	const name = "AGENTS.md"
	project, _, app := hookCheckout(t)
	requireRealizedAndCurrent(t, app, project)
	requireLedgerOwnership(t, project, name, realize.OwnershipGenerated)
	target := filepath.Join(project, name)
	before := readFile(t, target)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := runCLI(t, app, "check", "--project", project, "--agent", "codex")
	if code != cli.ExitChanges || !strings.Contains(stderr, "Missing generated file: AGENTS.md") ||
		!strings.Contains(stderr, "acr realize --agent codex --project '"+project+"'") || strings.Contains(stderr, "apply the reported changes") {
		t.Fatalf("check exit %d: %s", code, stderr)
	}
	requireRealizedAndCurrent(t, app, project)
	if got := readFile(t, target); !bytes.Equal(got, before) {
		t.Fatalf("recreated %s = %q, want %q", name, got, before)
	}
	requireLedgerOwnership(t, project, name, realize.OwnershipGenerated)
}

func TestApplicationDryRunAndConflictExitContracts(t *testing.T) {
	t.Parallel()

	projectRoot, packageRoot, state, value := realizationFixture(t)
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	target := filepath.Join(projectRoot, ".cursor", "hooks", "acr-hook.py")

	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "cursor", "--dry-run", "--json")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"ledgerChanged":true`) {
		t.Fatalf("dry-run exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("dry-run created target: %v", err)
	}
	writeFixture(t, target, []byte("user-owned\n"), 0o644)
	stdout, stderr, exitCode = runCLI(t, application, "realize", "--project", projectRoot, "--agent", "cursor", "--json")
	if exitCode != cli.ExitConflict || stdout != "" || !strings.Contains(stderr, `"code":"realization_conflict"`) {
		t.Fatalf("conflict exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

func TestApplicationRefusesPackageForOtherOS(t *testing.T) {
	t.Parallel()

	projectRoot, packageRoot, state, value := realizationFixture(t)
	value.SchemaVersion = manifest.CurrentSchemaVersion
	value.OS = []string{"windows"}
	value.Artifacts.Hooks = []manifest.HookArtifact{{
		ID: "stop", Event: manifest.HookStop, Path: "hooks/stop.sh",
	}}
	writeFixture(t, filepath.Join(packageRoot, "hooks", "stop.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "cursor", "--json")
	var result struct {
		OK    bool
		Error struct{ Code, Field, Message, Remedy string }
	}
	if err := json.Unmarshal([]byte(stderr), &result); err != nil {
		t.Fatalf("decode realize refusal %q: %v", stderr, err)
	}
	refusal := result.Error
	if exitCode != cli.ExitConflict || stdout != "" || result.OK || refusal.Code != "incompatible_package" ||
		refusal.Field != "os" || refusal.Remedy == "" ||
		!strings.Contains(refusal.Message, state.Lock.Dependencies[0].Source) ||
		!strings.Contains(refusal.Message, runtime.GOOS) {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q, want a structured compatibility refusal", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, ".cursor", "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("realize created hooks.json or stat failed: %v", err)
	}
}

func realizationFixture(t *testing.T) (string, string, dependency.State, manifest.Manifest) {
	t.Helper()
	projectRoot := t.TempDir()
	packageRoot := t.TempDir()
	writeFixture(t, filepath.Join(packageRoot, "rules", "guidance.md"), []byte("# Guidance\n"), 0o644)
	value := manifest.Manifest{Artifacts: manifest.Artifacts{Rules: []manifest.RuleArtifact{{
		ID: "guidance", Path: "rules/guidance.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways},
	}}}}
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.Declaration{{Source: "github:example/all-agents", Requested: "latest"}}},
		Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
			Source: "github:example/all-agents", Requested: "latest", Kind: dependency.ResolutionRelease,
			ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("0", 64),
		}}},
	}
	return projectRoot, packageRoot, state, value
}

func isolatedSkillContext(t *testing.T) context.Context {
	t.Helper()
	return adapter.WithGrokSystemFiles(t.Context(), t.TempDir())
}

func runCLI(t *testing.T, application cli.Application, args ...string) (string, string, int) {
	t.Helper()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	ctx := isolatedSkillContext(t)
	exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(ctx, args)
	return stdout.String(), stderr.String(), exitCode
}

func writeFixture(t *testing.T, filename string, content []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filename, mode); err != nil {
		t.Fatal(err)
	}
}

func TestRealizeReportsRollbackBeforeStaleAgentOffer(t *testing.T) {
	root := t.TempDir()
	after := []byte("schemaVersion: 2\nagents: [codex]\n")
	writeFixture(t, filepath.Join(root, "agents.yaml"), after, 0644)
	journal := fmt.Sprintf(`{"schemaVersion":1,"id":"interrupted","entries":[{"path":"agents.yaml","afterExists":true,"afterHash":"sha256:%x","afterMode":420}]}`, sha256.Sum256(after))
	writeFixture(t, filepath.Join(root, ".agents/.acr-transactions/interrupted/manifest.json"), []byte(journal), 0600)
	app := NewApplication(nil)
	result, err := app.Execute(t.Context(), cli.Invocation{Command: cli.CommandRealize, ProjectDirectory: root, OfferedAgainst: after, OfferedAgents: []string{"codex", "cursor"}})
	if err == nil || !strings.Contains(err.Error(), "changed after") || result.Message != "Rolled back the interrupted transaction." {
		t.Fatalf("recovery followed by stale offer: %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(root, "agents.yaml")); !os.IsNotExist(err) {
		t.Fatalf("rolled-back setup file: %v", err)
	}
}

func TestLockedInstallPreview(t *testing.T) {
	for _, agents := range [][]string{nil, {"codex"}} {
		root, _, app := uninstallFixture(t, agents, firstSource)
		app.fallback = dependency.NewApplication(noRemote{})
		if _, stderr, code := runCLI(t, app, "install", firstSource, "--if-missing", "--lock-only", "--non-interactive", "--project", root); code != 0 {
			t.Fatal(stderr)
		}
		stdout, stderr, code := runCLI(t, app, "install", firstSource, "--if-missing", "--dry-run", "--non-interactive", "--project", root)
		pending := "nothing would be realized"
		if len(agents) > 0 {
			pending = "Realization would apply"
		}
		if code != 0 || !strings.Contains(stdout, "Already locked "+firstSource) || strings.Contains(stdout, "installed") || !strings.Contains(stdout, pending) {
			t.Errorf("agents %v: exit %d: %s %s", agents, code, stdout, stderr)
		}
	}
}

func TestNewLocalInstallPreview(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root, source := t.TempDir(), t.TempDir()
	writeFixture(t, filepath.Join(source, manifest.Filename), []byte(`schemaVersion: 1
name: owner/plugin
version: 1.2.3
source: {repository: https://github.com/owner/plugin}
artifacts:
  rules:
    - {id: guidance, path: rules/guidance.md, activation: {mode: always}}
`), 0o644)
	writeFixture(t, filepath.Join(source, "rules/guidance.md"), []byte("# Guidance\n"), 0o644)
	writeFreshnessState(t, root, "none")
	stdout, stderr, code := runCLI(t, NewApplication(noRemote{}), "install", "file:"+source, "--dry-run", "--non-interactive", "--project", root)
	if code != 0 || !strings.Contains(stdout, "Would install github:owner/plugin") || !strings.Contains(stdout, "Realization would apply") ||
		strings.Count(stderr, "Would authorize") != 1 || strings.Contains(stderr, "installed") || strings.Contains(stderr, "acr uninstall") {
		t.Fatalf("exit %d: %s %s", code, stdout, stderr)
	}
}

func TestConvergedUpdateOmitsRealizationNotice(t *testing.T) {
	root := t.TempDir()
	writeFreshnessState(t, root, "outdated")
	app := NewApplication(noRemote{})
	if _, stderr, exit := runCLI(t, app, "realize", "--project", root); exit != 0 {
		t.Fatal(stderr)
	}
	stdout, stderr, exit := runCLI(t, app, "update", "--project", root)
	if exit != 0 || strings.Contains(stdout+stderr, "Realization is already current") {
		t.Fatalf("exit %d: %s%s", exit, stdout, stderr)
	}
}

func TestSessionMaintenanceNotices(t *testing.T) {
	t.Setenv("SESSION_START_MODE", "")
	root := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex", "grok"}, Freshness: "outdated"},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(noRemote{})
	if _, stderr, exit := runCLI(t, app, "realize", "--project", root); exit != 0 || !strings.Contains(stderr, "adapter_hook_skipped") {
		t.Fatalf("direct realize exit %d: %s", exit, stderr)
	}
	for _, mode := range []string{"native", "portable"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SESSION_START_MODE", mode)
			for _, command := range []string{"update", "realize"} {
				if _, stderr, exit := runCLI(t, app, command, "--project", root); exit != 0 || stderr != "" {
					t.Errorf("healthy session %s exit %d: %s", command, exit, stderr)
				}
			}
		})
	}
}

func TestSessionUpdateThenRealizeReportsSkippedHookOnChange(t *testing.T) {
	source, err := filepath.Abs("../preserve/testdata/json-existing/package")
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("SESSION_START_MODE", "native")
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			root := t.TempDir()
			state := dependency.State{
				Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex", "grok"}, Freshness: "none"},
				Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
			}
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			app := NewApplication(noRemote{})
			if _, stderr, code := runCLI(t, app, "install", source, "--lock-only", "--project", root); code != 0 {
				t.Fatal(stderr)
			}
			for i, command := range []string{"update", "realize", "update"} {
				args := []string{command, "--project", root}
				if format == "json" {
					args = append(args, "--json")
				}
				stdout, stderr, code := runCLI(t, app, args...)
				want := 0
				if i == 0 || format == "json" {
					want = 1
				}
				if code != 0 || strings.Count(stderr, "adapter_hook_skipped:") != want {
					t.Errorf("%s exit %d, want %d skipped-hook notices on stderr: %s", command, code, want, stderr)
				}
				if format == "json" {
					count := 0
					for _, notice := range grokNotices(t, stdout) {
						if notice.Code == "adapter_hook_skipped" {
							count++
						}
					}
					if count != want {
						t.Errorf("%s result.notices has %d skipped-hook notices, want %d", command, count, want)
					}
				}
			}
		})
	}
}

func runPrintedRecovery(t *testing.T, app *Application, project, stderr string) {
	t.Helper()
	_, command, found := strings.Cut(stderr, "run acr ")
	command, _, _ = strings.Cut(command, "\n")
	args, root, scoped := strings.Cut(command, " --project ")
	if !found || !scoped || root != "'"+project+"'" {
		t.Fatalf("missing project recovery command: %s", stderr)
	}
	if _, failure, code := runCLI(t, app, append(strings.Fields(args), "--project", project)...); code != 0 {
		t.Fatalf("acr %s exited %d: %s", command, code, failure)
	}
}

func TestManagedEditRecovery(t *testing.T) {
	t.Parallel()
	project, _, app := uninstallFixture(t, []string{"codex"}, "github:example/all-agents")
	initRepository(t, project)
	if _, stderr, code := runCLI(t, app, "realize", "--track", "--project", project); code != 0 {
		t.Fatal(stderr)
	}
	path := filepath.Join(project, "AGENTS.md")
	original := readFile(t, path)
	edited := bytes.Replace(original, []byte("# Guidance from"), []byte("# My edit"), 1)
	writeFixture(t, path, edited, 0644)
	retry := "acr realize --project '" + project + "'"
	for _, command := range []string{"realize", "verify"} {
		want := cli.ExitChanges
		if command == "realize" {
			want = cli.ExitConflict
		}
		_, stderr, code := runCLI(t, app, command, "--project", project)
		if code != want ||
			!strings.Contains(stderr, "AGENTS.md") || !strings.Contains(stderr, "move") ||
			!strings.Contains(stderr, retry) || !bytes.Equal(readFile(t, path), edited) {
			t.Errorf("%s exit %d: %s", command, code, stderr)
		}
		if command == "realize" && (!strings.Contains(stderr, "github:example/all-agents") || !strings.Contains(stderr, "Nothing was overwritten") ||
			strings.Contains(stderr, "ledger-owned marker")) {
			t.Errorf("edited block: %s", stderr)
		}
	}
	_, preview, exit := runCLI(t, app, "realize", "--dry-run", "--project", project)
	if exit != cli.ExitConflict || !strings.Contains(preview, "move") || !bytes.Equal(readFile(t, path), edited) {
		t.Fatalf("preview exit %d: %s", exit, preview)
	}
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLI(t, app, "verify", "--project", project)
	if code != cli.ExitChanges || !strings.Contains(stderr, "missing\nRun "+retry) || strings.Contains(stderr, "move") {
		t.Errorf("missing file exit %d: %s", code, stderr)
	}
	runPrintedRecovery(t, app, project, preview)
	if !bytes.Equal(readFile(t, path), original) || !bytes.Equal(readFile(t, path+".saved"), edited) {
		t.Fatalf("recovery must regenerate the original and preserve the backup: %s", preview)
	}
}

func TestUpdateChangedLocalRecovery(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	project, source := t.TempDir(), filepath.Join(t.TempDir(), "My Plugin")
	writeFixture(t, filepath.Join(source, manifest.Filename), []byte("schemaVersion: 1\nname: owner/plugin\nversion: 1.0.0\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n"), 0644)
	rule := filepath.Join(source, "guidance.md")
	writeFixture(t, rule, []byte("original\n"), 0644)
	app := NewApplication(noRemote{})
	if err := dependency.WriteState(project, dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"}, Freshness: "none"},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := runCLI(t, app, "install", "file:"+source, "--project", project); code != 0 {
		t.Fatal(stderr)
	}
	writeFixture(t, rule, []byte("changed\n"), 0644)
	out, stderr, code := runCLI(t, app, "update", "--project", project)
	if code != cli.ExitOperational || strings.Contains(out+stderr, "unchanged") || strings.Contains(stderr, "acr realize") ||
		!strings.Contains(stderr, source) || !strings.Contains(stderr, "acr install --project '"+project+"'") {
		t.Fatalf("update exit %d: %s%s", code, out, stderr)
	}
	_, preview, exit := runCLI(t, app, "update", "--dry-run", "--project", project)
	if exit != cli.ExitOperational || !strings.Contains(preview, "No dependency changes were written") {
		t.Fatalf("preview exit %d: %s", exit, preview)
	}
	runPrintedRecovery(t, app, project, preview)
	if _, stderr, code := runCLI(t, app, "check", "--project", project); code != 0 {
		t.Fatalf("check after recovery: %s", stderr)
	}
	if !strings.Contains(preview, "writes") {
		t.Fatalf("missing write notice: %s", preview)
	}
}

func TestSharedEditRecovery(t *testing.T) {
	t.Parallel()
	project, _, app := freshCheckout(t, []byte(committedProjectText))
	initRepository(t, project)
	if _, stderr, code := runCLI(t, app, "realize", "--track", "--project", project); code != 0 {
		t.Fatal(stderr)
	}
	path := filepath.Join(project, "AGENTS.md")
	original := readFile(t, path)
	writeFixture(t, path, bytes.Replace(original, []byte("# Guidance"), []byte("# My edit"), 1), 0644)
	for _, cmd := range []string{"realize", "verify"} {
		_, stderr, code := runCLI(t, app, cmd, "--project", project)
		if code == 0 || strings.Contains(stderr, "move") || !strings.Contains(stderr, "restore the reviewed managed blocks") {
			t.Errorf("%s exit %d: %s", cmd, code, stderr)
		}
	}
}

func TestVerifyJSONFileRepair(t *testing.T) {
	t.Parallel()
	for _, missing := range []bool{false, true} {
		project, _, app := uninstallFixture(t, []string{"codex"}, firstSource)
		initRepository(t, project)
		if _, stderr, code := runCLI(t, app, "realize", "--track", "--project", project); code != 0 {
			t.Fatal(stderr)
		}
		path := filepath.Join(project, "AGENTS.md")
		original := readFile(t, path)
		if missing {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		} else {
			writeFixture(t, path, bytes.Replace(original, []byte("# Guidance from"), []byte("# My edit to"), 1), 0644)
		}
		_, human, code := runCLI(t, app, "verify", "--project", project)
		if code != cli.ExitChanges {
			t.Fatal(human)
		}
		stdout, stderr, code := runCLI(t, app, "verify", "--json", "--project", project)
		var envelope struct{ Error struct{ Message string } }
		if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
			t.Fatal(err)
		}
		message := envelope.Error.Message
		command := cli.ProjectCommand(project, "acr", "realize")
		action := "move \"AGENTS.md\" to an unused backup name, then run " + command
		if missing {
			action = "Run " + command + " to regenerate it."
		}
		jsonCommand := cli.ProjectCommand(project, "acr", "realize", "--json")
		if code != cli.ExitChanges || !strings.Contains(message, strings.Replace(action, command, jsonCommand, 1)) || !strings.Contains(human, action) {
			t.Fatalf("human %s; JSON %s%s", human, stdout, stderr)
		}
		if !missing {
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
		}
		start := strings.Index(message, jsonCommand)
		runPrintedRecovery(t, app, project, "run "+message[start:start+len(jsonCommand)])
		if !bytes.Equal(readFile(t, path), original) {
			t.Fatal("repair did not restore the tracked file")
		}
	}
}

func TestMissingLocalLockRecovery(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	for _, tc := range []string{"unchanged", "changed", "changed rule", "unauthorized", "legacy receipt", "foreign receipt", "verify tracked"} {
		t.Run(tc, func(t *testing.T) {
			project, source := t.TempDir(), t.TempDir()
			doc := "schemaVersion: 1\nname: owner/plugin\nversion: 1.0.0\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: rule.md\n      activation:\n        mode: always\n"
			writeFixture(t, filepath.Join(source, manifest.Filename), []byte(doc), 0644)
			writeFixture(t, filepath.Join(source, "rule.md"), []byte("Local guidance.\n"), 0644)
			app := NewApplication(noRemote{})
			if err := dependency.WriteState(project, dependency.State{Project: dependency.Project{SchemaVersion: 2, Agents: []string{"codex"}, Freshness: "none"}, Lock: dependency.Lockfile{SchemaVersion: 2}}); err != nil {
				t.Fatal(err)
			}
			if _, stderr, code := runCLI(t, app, "install", "file:"+source, "--project", project); code != 0 {
				t.Fatal(stderr)
			}
			lock := filepath.Join(project, dependency.LockFilename)
			want := readFile(t, lock)
			if tc == "unauthorized" {
				t.Setenv("ACR_STATE_HOME", t.TempDir())
			}
			if tc == "foreign receipt" {
				file := filepath.Join(project, appliedPath)
				writeFixture(t, file, replaceAppliedField(t, readFile(t, file), "inode", "0"), 0644)
			}
			if tc == "legacy receipt" {
				file := filepath.Join(project, appliedPath)
				var receipt realize.AppliedReceipt
				if err := json.Unmarshal(readFile(t, file), &receipt); err != nil {
					t.Fatal(err)
				}
				receipt.LocalLockHash = ""
				receipt.SchemaVersion = 2
				if len(receipt.Directories) > 0 {
					receipt.SchemaVersion = 3
				}
				data, err := json.Marshal(receipt)
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, file, data, 0644)
			}
			if tc == "verify tracked" {
				if _, stderr, code := runCLI(t, app, "realize", "--track", "--project", project); code != 0 {
					t.Fatal(stderr)
				}
			}
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if tc == "changed" {
				writeFixture(t, filepath.Join(source, manifest.Filename), []byte(strings.Replace(doc, "1.0.0", "1.1.0", 1)), 0644)
			}
			if tc == "changed rule" {
				writeFixture(t, filepath.Join(source, "rule.md"), []byte("Updated local guidance.\n"), 0644)
			}
			before := hashProjectTree(t, project)
			command := "realize"
			if tc == "verify tracked" {
				command = "verify"
			}
			if tc == "unchanged" {
				if _, stderr, code := runCLI(t, app, "realize", "--dry-run", "--project", project); code != 0 || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Fatalf("preview exit %d: %s", code, stderr)
				}
			}
			out, stderr, code := runCLI(t, app, command, "--project", project)
			if tc == "unchanged" {
				if code != 0 || !strings.Contains(out, "Rebuilt "+dependency.LockFilename) || !bytes.Equal(want, readFile(t, lock)) {
					t.Fatalf("realize exit %d: %s%s", code, out, stderr)
				}
				after := hashProjectTree(t, project)
				delete(after, dependency.LockFilename)
				if !reflect.DeepEqual(before, after) {
					t.Fatal("lock rebuild changed other project files")
				}
				return
			}
			wantExit := cli.ExitOperational
			if command == "verify" {
				wantExit = cli.ExitChanges
			}
			if code != wantExit || !strings.Contains(stderr, dependency.LockFilename+" is missing") || strings.Contains(stderr, "retry") || strings.Contains(stderr, "/issues") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("%s exit %d: %s", command, code, stderr)
			}
			_, repair, found := strings.Cut(stderr, "run acr ")
			if !found {
				t.Fatal(stderr)
			}
			line, _, _ := strings.Cut(repair, "\n")
			args, err := exec.Command("sh", "-c", `acr() { printf '%s\0' "$@"; }; acr `+line).Output()
			if err != nil {
				t.Fatal(err)
			}
			if _, failure, code := runCLI(t, app, strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")...); code != 0 {
				t.Fatal(failure)
			}
			if command == "verify" {
				if _, stderr, code := runCLI(t, app, "verify", "--project", project); code != 0 {
					t.Fatal(stderr)
				}
			}
		})
	}
}
