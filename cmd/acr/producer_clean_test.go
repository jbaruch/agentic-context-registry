package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const cleanPublisher = `name: Publish
on:
  push:
    branches: [main]
jobs:
  publish:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: tesslio/patch-version-publish@v1
        with:
          token: ${{ secrets.TESSL_TOKEN }}
          path: packages/compass
  test:
    runs-on: ubuntu-latest
    steps:
      - run: ./tests/check.sh
`

func cleanProducerFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	journeyGit(t, root, "init", "-q", "-b", "main")
	reverify2Put(t, root, "packages/compass/.tessl-plugin/plugin.json", `{"name":"legacy/compass","version":"1.2.3","repository":"https://github.com/legacy/compass","skills":["skills/router","skills/answer"],"rules":["rules/context.md"],"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/start.sh"]}]}]}}`+"\n", 0o644)
	reverify2Put(t, root, "packages/compass/skills/router/SKILL.md", "---\nname: router\ndescription: Route to the bundled helper.\n---\n# Router; command reference\nRun `.tessl/plugins/legacy/compass/skills/router/run.sh`.\nForeign `.tessl/plugins/foreign/unchanged/skills/helper/run.sh`.\n", 0o644)
	reverify2Put(t, root, "packages/compass/skills/router/run.sh", "#!/bin/sh\nset -eu\nexec .tessl/plugins/legacy/compass/skills/answer/check.sh\n", 0o751)
	reverify2Put(t, root, "packages/compass/skills/answer/SKILL.md", "---\nname: answer\ndescription: Report the fixed answer.\n---\n# Answer\nRun `skills/answer/check.sh`.\n", 0o644)
	reverify2Put(t, root, "packages/compass/skills/answer/check.sh", "#!/bin/sh\nset -eu\nprintf 'compass:42\\n'\n", 0o751)
	reverify2Put(t, root, "packages/compass/skills/answer/data.txt", "answer=42\n", 0o640)
	reverify2Put(t, root, "packages/compass/skills/answer/LICENSE", "Original compass author. Retain this notice.\n", 0o644)
	reverify2Put(t, root, "packages/compass/rules/context.md", "---\nalwaysApply: true\n---\n# Context\nRun `skills/answer/check.sh`.\n", 0o644)
	reverify2Put(t, root, "packages/compass/hooks/start.sh", "#!/bin/sh\nset -eu\nprintf 'compass-hook\\n'\n", 0o755)
	reverify2Put(t, root, ".github/workflows/publish.yml", cleanPublisher, 0o644)
	reverify2Put(t, root, "AGENTS.md", "User-owned agent instructions.\n", 0o644)
	reverify2Put(t, root, "tessl.json", `{"dependencies":{"foreign/unchanged":{"version":"4.5.6"}}}`+"\n", 0o644)
	reverify2Put(t, root, ".tessl/plugins/foreign/unchanged/untouched", "foreign bytes\n", 0o644)
	return root
}

// TestCleanProducerCLIPublishRoundtrip starts with the shipped binary. Network
// operations use the existing composed-subprocess HTTP lane with the production
// GitHub client; publication creates the actual assets installed by consumers.
func TestCleanProducerCLIPublishRoundtrip(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	const target = "example/observatory"
	binary := journeyBuiltBinary(t)
	github := newJourneyGitHub(t)
	producer := newJourneyProject(t, github)
	root := cleanProducerFixture(t)
	selected := filepath.Join(root, "packages/compass")
	args := []string{"migrate", "tessl-plugin", selected, "--acr-only", "--repository", "https://github.com/" + target, "--package-version", "5.6.7", "--json"}
	before := snapshotProjectTree(t, root)
	dry := producer.runBinary(binary, 0, append(append([]string{}, args...), "--dry-run")...)
	report := journeyResult(t, dry.stdout)
	if report["package"] != target || report["version"] != "5.6.7" || report["wrote"] != false {
		t.Fatalf("preview=%#v", report)
	}
	if !strings.Contains(dry.stdout, "packages/compass/skills/router") || !strings.Contains(dry.stdout, "beforeMode") || !strings.Contains(dry.stdout, "publishedFiles") {
		t.Fatal("preview omits reviewable delta")
	}
	plain := producer.runBinary(binary, 0, append(slices.Clone(args[:len(args)-1]), "--dry-run")...)
	var found bool
	for _, item := range report["changes"].([]any) {
		change := item.(map[string]any)
		diff, _ := change["diff"].(string)
		if strings.Contains(diff, "# Router; command reference") {
			found = true
			if !strings.Contains(plain.stdout, diff) {
				t.Fatalf("text preview changed the diff for %s", change["path"])
			}
		}
	}
	if !found {
		t.Fatal("expected the router skill diff in the preview")
	}
	assertTreeUnchanged(t, before, root, "clean migration dry-run")
	applied := producer.runBinary(binary, 0, args...)
	if journeyResult(t, applied.stdout)["wrote"] != true {
		t.Fatal("apply wrote nothing")
	}
	value, err := manifest.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if value.Name != target || value.Version != "5.6.7" || value.Source.TesslIdentity != "" {
		t.Fatalf("manifest=%+v", value)
	}
	if _, err := os.Lstat(filepath.Join(root, "packages/compass/.tessl-plugin/plugin.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("selected manifest was not retired")
	}
	assertCleanMode(t, root, "packages/compass/skills/answer/check.sh", 0o751)
	assertCleanMode(t, root, "packages/compass/skills/answer/data.txt", 0o640)
	assertFileBody(t, root, "AGENTS.md", "User-owned agent instructions.\n")
	assertFileBody(t, root, ".tessl/plugins/foreign/unchanged/untouched", "foreign bytes\n")
	assertFileBody(t, root, "tessl.json", `{"dependencies":{"foreign/unchanged":{"version":"4.5.6"}}}`+"\n")
	if body, err := os.ReadFile(filepath.Join(root, ".github/workflows/publish.yml")); err != nil || !strings.Contains(string(body), "      - run: ./tests/check.sh\n") {
		t.Fatal("independent tests changed")
	}
	settled := snapshotProjectTree(t, root)
	repeated := producer.runBinary(binary, 0, args...)
	if journeyResult(t, repeated.stdout)["wrote"] != false || journeyResult(t, repeated.stdout)["current"] != true {
		t.Fatal("rerun not current")
	}
	assertTreeUnchanged(t, settled, root, "clean migration rerun")

	// No edits, chmod, fixture patching or replacement files occur between
	// conversion and publication. Git performs its documented mode normalization.
	journeyGit(t, root, "add", "-A")
	journeyGit(t, root, "commit", "-qm", "Convert fixture through the CLI")
	journeyGit(t, root, "tag", "v5.6.7")
	commit := journeyGit(t, root, "rev-parse", "HEAD")
	github.PublishSource(target, "v5.6.7", commit, journeyGitSourceArchive(t, root, "v5.6.7", commit))
	producer.runSubprocess(0, "publish", root, "--dry-run", "--json")
	producer.runSubprocess(0, "publish", root, "--json")
	releases := github.Repository(target).Releases
	if len(releases) != 1 || releases[0].Draft || len(releases[0].Assets) != 3 {
		t.Fatalf("publication=%+v", releases)
	}
	foundArchive := false
	for _, asset := range releases[0].Assets {
		if !strings.HasSuffix(asset.Name, ".tar.gz") {
			continue
		}
		foundArchive = true
		zr, err := gzip.NewReader(bytes.NewReader(asset.Bytes))
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(zr)
		modes := map[string]int64{}
		for {
			header, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(header.Name, "observatory-5.6.7/") {
				t.Fatalf("unexpected package archive root: %s", header.Name)
			}
			modes[strings.TrimPrefix(header.Name, "observatory-5.6.7/")] = header.Mode
		}
		if err := zr.Close(); err != nil {
			t.Fatal(err)
		}
		for name, mode := range map[string]int64{"packages/compass/skills/answer/check.sh": 0o755, "packages/compass/skills/answer/data.txt": 0o644} {
			if modes[name] != mode {
				t.Fatalf("published %s mode=%o, want %o; entries=%v", name, modes[name], mode, modes)
			}
		}
		if _, included := modes[".acr-producer-migration.json"]; included {
			t.Fatal("private receipt was published")
		}
	}
	if !foundArchive {
		t.Fatal("publication did not create a package archive")
	}

	consumer := newJourneyProject(t, github)
	consumer.runSubprocess(0, "init", "--agent", "claude-code", "--agent", "codex", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	consumer.runSubprocess(0, "install", "github:"+target, "--non-interactive")
	consumer.runSubprocess(0, "realize")
	consumer.runSubprocess(0, "check")
	for _, agent := range []string{".claude", ".codex", ".cursor"} {
		router := nativeSkillDirectory(agent, target, "router")
		answer := nativeSkillDirectory(agent, target, "answer")
		body := readProjectFile(t, consumer, router+"/SKILL.md")
		if !strings.Contains(body, ".tessl/plugins/foreign/unchanged/skills/helper/run.sh") || strings.Contains(body, ".tessl/plugins/legacy/compass") {
			t.Fatalf("%s reference ownership lost: %s", agent, body)
		}
		assertCleanMode(t, consumer.root, router+"/run.sh", 0o755)
		assertCleanMode(t, consumer.root, answer+"/check.sh", 0o755)
		assertCleanMode(t, consumer.root, answer+"/data.txt", 0o644)
		assertFileBody(t, consumer.root, answer+"/LICENSE", "Original compass author. Retain this notice.\n")
		run := exec.Command(filepath.Join(consumer.root, router, "run.sh"))
		run.Dir = consumer.root
		run.Env = []string{"PATH="} // No Tessl, chmod repair, or interpreter prefix.
		output, err := run.CombinedOutput()
		if err != nil || string(output) != "compass:42\n" {
			t.Fatalf("direct %s helper=%q %v", agent, output, err)
		}
	}
	consumer.runSubprocess(0, "check")
}

func assertCleanMode(t *testing.T, root, name string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s mode=%o, want %o", name, info.Mode().Perm(), want)
	}
}

// Fixture bytes are adopted unchanged from the lead's immutable mode-000 probe.
func TestCorrection14CleanCLINativeModeRefusal(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getuid() == 0 {
		t.Skip("actual read ACL requires nonroot macOS")
	}
	binary := journeyBuiltBinary(t)
	root := t.TempDir()
	reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name": "origin/demo", "version": "1.2.3", "skills": ["skills/check"]}`+"\n", 0644)
	reverify2Put(t, root, "skills/check/SKILL.md", "# Check\nRead `.tessl/plugins/origin/demo/skills/check/reference.md`.\n", 0644)
	reverify2Put(t, root, "skills/check/reference.md", "Ordinary support.\n", 0644)
	filename := filepath.Join(root, "skills/check/SKILL.md")
	user, err := exec.Command("id", "-un").Output()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("chmod", "+a", "user:"+strings.TrimSpace(string(user))+" allow read", filename).CombinedOutput(); err != nil {
		t.Fatalf("ACL setup: %v %s", err, out)
	}
	if err := os.Chmod(filename, 0); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotProjectTree(t, root)
	acl, err := exec.Command("ls", "-lde", filename).Output()
	if err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	for _, phase := range []string{"preview", "apply-request", "repeat"} {
		t.Run(phase, func(t *testing.T) {
			args := []string{"migrate", "tessl-plugin", "--acr-only", "--repository", "https://github.com/destination/demo", "--json", "--project", root}
			if phase == "preview" {
				args = append(args, "--dry-run")
			}
			command := exec.Command(binary, args...)
			command.Env = append(os.Environ(), "TMPDIR="+stage)
			var stdout, stderr bytes.Buffer
			command.Stdout = &stdout
			command.Stderr = &stderr
			err := command.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("refusal exit: %v %s %s", err, &stdout, &stderr)
			}
			var envelope struct {
				Error  struct{ Code, Message, Field string }
				Result struct{ Wrote, Current bool }
			}
			if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.Error.Code != "unsupported_file_mode" || envelope.Error.Field != "skills/check/SKILL.md" || envelope.Result.Wrote || envelope.Result.Current {
				t.Fatalf("refusal: %s", &stderr)
			}
			assertTreeUnchanged(t, before, root, "mode000 refusal")
			current, err := os.Stat(filename)
			if err != nil || !os.SameFile(original, current) || current.Mode().Perm() != 0 {
				t.Fatal("original inode/mode changed")
			}
			currentACL, err := exec.Command("ls", "-lde", filename).Output()
			if err != nil || !bytes.Equal(acl, currentACL) {
				t.Fatal("original ACL changed")
			}
			entries, err := os.ReadDir(stage)
			if err != nil || len(entries) != 0 {
				t.Fatal("unexpected validation stage")
			}
			t.Logf("uid=%d: %s typed refusal, full inventory/inode/ACL intact", os.Getuid(), phase)
		})
	}
}

func TestProducerRefusalListsEveryFileBeforeWrites(t *testing.T) {
	binary := journeyBuiltBinary(t)
	for _, tc := range []struct {
		name, field, path, reason string
	}{
		{name: "file blockers"},
		{"native-hook", `"nativeHooks":{"claude-code":{"Stop":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/stop.sh"]}]}]}},`, "hooks/stop.sh", "nativeHooks for hooks/stop.sh on claude-code run on claude-code; converting would also fire on claude-code, codex, cursor. Move the entry into consensus hooks before conversion"},
		{"private-package", `"private":true,`, ".tessl-plugin/plugin.json", `private: true cannot be honored because visibility of "https://github.com/example/manual" could not be read; GitHub could not be reached or failed to answer; check network access and retry`},
		{name: "unicode-emphasis"},
		{name: "unicode-token"},
		{name: "workflow-dependencies"},
		{name: "matcher-hooks"},
		{name: "nested-combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, stateHome := t.TempDir(), t.TempDir()
			journeyGit(t, root, "init", "-q", "-b", "main")
			name, selected := tc.name, root
			var findings []map[string]string
			var offlineEnv []string
			if name == "private-package" || name == "nested-combined" {
				offlineEnv = offlineMigrationEnv(t, stateHome)
			}
			switch name {
			case "file blockers":
				reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/manual","version":"1.2.3","skills":["skills/check"]}`+"\n", 0o644)
				reverify2Put(t, root, "skills/check/SKILL.md", "# Check\nRun `tessl login`.\n", 0o644)
				reverify2Put(t, root, "skills/check/config.py", "from pathlib import Path\nstate = Path('tessl.json')\n", 0o644)
				reverify2Put(t, root, "skills/check/install.sh", "#!/bin/sh\ntessl install example/manual\n", 0o755)
				reverify2Put(t, root, ".github/CODEOWNERS", "# tessl install example/manual\n* @example\n", 0o644)
				reverify2Put(t, root, ".github/workflows/review.yml", "on: pull_request\njobs:\n  review:\n    runs-on: ubuntu-latest\n    steps:\n      - run: tessl review run\n", 0o644)
				const first = "Tessl-dependent file outside the recognized standalone publisher requires manual migration"
				const login = "line 2: Tessl login has no established ACR authentication contract"
				const install = "line 2: Tessl install leaves source identity, version selection and materialization unresolved"
				const workflow = "Tessl-dependent workflow is not the recognized standalone publisher; its commands and policy require manual migration"
				const config = "line 2: Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"
				findings = []map[string]string{
					{"path": ".github/CODEOWNERS", "reason": first},
					{"path": ".github/workflows/review.yml", "reason": workflow, "text": strings.Replace(workflow, "; ", "\n", 1)},
					{"path": "skills/check/SKILL.md", "reason": login},
					{"path": "skills/check/config.py", "reason": config},
					{"path": "skills/check/install.sh", "reason": install},
				}

			case "native-hook", "private-package":
				reverify2Put(t, root, ".tessl-plugin/plugin.json", `{`+tc.field+`"name":"example/manual","version":"1.2.3","skills":["skills/check"]}`+"\n", 0o644)
				reverify2Put(t, root, "hooks/stop.sh", "#!/bin/sh\nexit 0\n", 0o755)
				reverify2Put(t, root, "skills/check/SKILL.md", "# Check\nRead `skills/check/paths.md`.\n", 0o644)
				reverify2Put(t, root, "skills/check/config.py", "from pathlib import Path\nstate = Path('tessl.json')\n", 0o644)
				reverify2Put(t, root, "skills/check/paths.md", "Run `skills/check/missing.sh`.\n", 0o644)
				const config = "line 2: Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"
				const reference = "owned reference is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"
				findings = []map[string]string{{"path": tc.path, "reason": tc.reason}}
				findings = append(findings, []map[string]string{
					{"path": "skills/check/config.py", "reason": config},
					{"path": "skills/check/paths.md", "reason": reference},
				}...)
			case "unicode-emphasis", "unicode-token":
				reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/manual","version":"1.2.3","skills":["é/check"]}`+"\n", 0o644)
				source := "Read **é/check/missing.sh**.\n"
				reason := `owned reference is in an unsupported context; the file requires manual migration`
				if name == "unicode-token" {
					source = "Read `é/check/missing.sh`.\n"
					reason = "owned reference is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"
				}
				reverify2Put(t, root, "é/check/SKILL.md", "# Check\n"+source+"Read `é/check/another.sh`.\n", 0o644)
				reverify2Put(t, root, "é/check/config.py", "from pathlib import Path\nstate = Path('tessl.json')\n", 0o644)
				findings = []map[string]string{
					{"path": "é/check/SKILL.md", "reason": reason},
					{"path": "é/check/config.py", "reason": "line 2: Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"},
				}
			case "workflow-dependencies":
				reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/manual","version":"1.2.3","skills":["skills/check"]}`+"\n", 0o644)
				reverify2Put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
				publisher := strings.Replace(cleanPublisher, "path: packages/compass", "path: .", 1)
				publisher = strings.Replace(publisher, "  publish:\n", "  publish:\n    name: 123\n", 1)
				publisher = strings.Replace(publisher, "  test:\n", "  test:\n    needs: publish\n", 1)
				publisher += "  second:\n    needs: publish\n    runs-on: ubuntu-latest\n    steps: []\n"
				reverify2Put(t, root, ".github/workflows/publish.yml", publisher, 0o644)
				reverify2Put(t, root, ".github/workflows/review.yml", "name: Review\njobs:\n  review:\n    steps:\n      - run: tessl review\n", 0o644)
				findings = []map[string]string{
					{"path": ".github/workflows/publish.yml", "reason": "unsupported Tessl workflow/review policy: job test has dependencies; the file requires manual migration to preserve its policy"},
					{"path": ".github/workflows/review.yml", "reason": "Tessl-dependent workflow is not the recognized standalone publisher; its commands and policy require manual migration", "text": "Tessl-dependent workflow is not the recognized standalone publisher\nits commands and policy require manual migration"},
				}
			case "matcher-hooks":
				reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/manual","version":"1.2.3","skills":["skills/check"],"nativeHooks":{"claude-code":{"PreToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/one.sh","tessl.json"]},{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/two.sh","tessl.json"]}]}],"Stop":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/three.sh","--one"]}]}]},"codex":{"Stop":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/three.sh","--two"]}]}]}}}`+"\n", 0o644)
				reverify2Put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
				for _, hook := range []string{"one", "two", "three"} {
					reverify2Put(t, root, "hooks/"+hook+".sh", "#!/bin/sh\nexit 0\n", 0o755)
				}
				findings = []map[string]string{
					{"path": ".tessl-plugin/plugin.json", "reason": `hook matcher "Edit" has no agent-plugin.yaml field; use matcher Bash on PreToolUse, move the restriction into the hook script, or drop the matcher`},
					{"path": "hooks/one.sh", "reason": "nativeHooks for hooks/one.sh on claude-code run on claude-code; converting would also fire on claude-code, codex, cursor. Move the entry into consensus hooks before conversion"},
					{"path": "hooks/two.sh", "reason": "nativeHooks for hooks/two.sh on claude-code run on claude-code; converting would also fire on claude-code, codex, cursor. Move the entry into consensus hooks before conversion"},
					{"path": "hooks/three.sh", "reason": "hook command bodies for hooks/three.sh on stop diverge; keep one command form or move the consensus into hooks"},
				}
			case "nested-combined":
				selected = filepath.Join(root, "plugins/orbit")
				reverify2Put(t, selected, ".tessl-plugin/plugin.json", `{"name":"example/manual","version":"1.2.3","private":true,"rules":["rules/one.md","rules/two.md","rules/scoped.md"],"skills":["skills/check"],"nativeHooks":{"claude-code":{"Stop":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/one.sh","tessl.json"]},{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/two.sh"]}]}]}}}`+"\n", 0o644)
				reverify2Put(t, selected, "skills/check/SKILL.md", "# Check\nRun **skills/check/missing.sh**.\n", 0o644)
				reverify2Put(t, selected, "rules/scoped.md", "---\nalwaysApply: false\napplyTo: tessl.json — Tessl config\n---\n# Scoped\n", 0o644)
				findings = []map[string]string{
					{"path": "plugins/orbit/.tessl-plugin/plugin.json", "reason": `private: true cannot be honored because visibility of "https://github.com/example/manual" could not be read; GitHub could not be reached or failed to answer; check network access and retry`,
						"text": "private: true cannot be honored because visibility of \"https://github.com/example/manual\" could not be read\nGitHub could not be reached or failed to answer\ncheck network access and retry"},
					{"path": "plugins/orbit/skills/check/SKILL.md", "reason": `owned reference is in an unsupported context; the file requires manual migration`},
					{"path": "plugins/orbit/rules/scoped.md", "reason": "Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"},
				}
				for _, file := range []string{"one", "two"} {
					reverify2Put(t, selected, "rules/"+file+".md", "# Rule\n", 0o644)
					reverify2Put(t, selected, "hooks/"+file+".sh", "#!/bin/sh\nexit 0\n", 0o755)
					findings = append(findings,
						map[string]string{"path": "plugins/orbit/rules/" + file + ".md", "reason": "rule rules/" + file + ".md has no YAML frontmatter; set alwaysApply and convert again"},
						map[string]string{"path": "plugins/orbit/hooks/" + file + ".sh", "reason": "nativeHooks for hooks/" + file + ".sh on claude-code run on claude-code; converting would also fire on claude-code, codex, cursor. Move the entry into consensus hooks before conversion"})
				}
				for _, file := range []string{"NOTICE", "plugins/orbit/LICENSE"} {
					reverify2Put(t, root, file, "Preserve this notice.\n", 0o644)
					findings = append(findings, map[string]string{"path": file, "reason": "required license/notice file is outside the published inventory; place it at a supported root license path or inside a declared artifact before clean conversion",
						"text": "required license/notice file is outside the published inventory\nplace it at a supported root license path or inside a declared artifact before clean conversion"})
				}
			}
			sort.Slice(findings, func(i, j int) bool { return findings[i]["path"] < findings[j]["path"] })
			headline := fmt.Sprintf("%d file(s) block conversion; see each file's next action", len(findings))
			before := snapshotProjectTree(t, root)
			args := []string{"migrate", "tessl-plugin", selected, "--acr-only", "--repository", "https://github.com/example/manual"}
			if name == "file blockers" {
				stdout, stderr, exit := runProducerBinary(t, binary, stateHome, offlineEnv, append(slices.Clone(args), "--dry-run")...)
				if exit != 1 || stdout != "" {
					t.Fatalf("text refusal: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
				}
				assertProducerBlockerText(t, stderr, headline, findings)
				assertTreeUnchanged(t, before, root, "preview refusal")
			}
			stdout, stderr, exit := runProducerBinary(t, binary, stateHome, offlineEnv, append(args, "--json")...)
			if exit != 1 || stdout != "" {
				t.Fatalf("JSON refusal: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
			}
			var envelope struct {
				Result map[string]json.RawMessage     `json:"result"`
				Error  struct{ Code, Message string } `json:"error"`
			}
			if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
				t.Fatal(err)
			}
			assertProducerBlockerJSON(t, envelope.Result["blockers"], findings)
			if envelope.Error.Code != "unsupported_semantic_conversion" || envelope.Error.Message != headline || string(envelope.Result["wrote"]) != "false" {
				t.Fatalf("incomplete JSON refusal: %s", stderr)
			}
			for _, removed := range []string{"agentRuns", "policyChanges"} {
				if _, exists := envelope.Result[removed]; exists {
					t.Fatalf("dead report field %s", removed)
				}
			}
			assertTreeUnchanged(t, before, root, "complete JSON refusal")
		})
	}
}

func assertProducerBlockerText(t *testing.T, text, headline string, findings []map[string]string) {
	t.Helper()
	if !strings.HasPrefix(text, "acr migrate: "+strings.ReplaceAll(headline, "; ", "\n")+"\nClean conversion refused before writes:\n") {
		t.Fatalf("unexpected refusal heading: %s", text)
	}
	for _, finding := range findings {
		reason := finding["reason"]
		if text, split := finding["text"]; split {
			reason = strings.ReplaceAll(text, "\n", "\n    ")
		}
		line := regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(finding["path"]) + `(?::[0-9,]+)?: ` + regexp.QuoteMeta(reason) + `\n    [^\n]+\n`)
		match := line.FindStringIndex(text)
		if match == nil {
			t.Fatalf("missing ordered blocker %v in %s", finding, text)
		}
		text = text[match[1]:]
	}
	if text != "" {
		t.Fatalf("unexpected remaining blocker text: %s", text)
	}
}

func assertProducerBlockerJSON(t *testing.T, raw json.RawMessage, findings []map[string]string) {
	t.Helper()
	var blockers []struct{ Path, Reason, Remedy string }
	if err := json.Unmarshal(raw, &blockers); err != nil || len(blockers) != len(findings) {
		t.Fatalf("invalid blocker list: %s (%v)", raw, err)
	}
	for i, want := range findings {
		if got := blockers[i]; got.Path != want["path"] || got.Reason != want["reason"] || got.Remedy == "" {
			t.Fatalf("blocker %d = %+v, want %v with a remedy", i, got, want)
		}
	}
}

func TestProducerLicenseInventoryCollisionRemainsInvalidPath(t *testing.T) {
	root, stateHome := t.TempDir(), t.TempDir()
	reverify2Put(t, root, "LICENSE", "MIT\n", 0o644)
	if _, err := os.Stat(filepath.Join(root, "license")); err == nil {
		t.Skip("LICENSE and license/pkg require a case-sensitive volume; the MapFS regression runs on every host")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	binary := journeyBuiltBinary(t)
	journeyGit(t, root, "init", "-q", "-b", "main")
	packageRoot := filepath.Join(root, "license/pkg")
	reverify2Put(t, packageRoot, ".tessl-plugin/plugin.json", `{"name":"example/manual","version":"1.2.3","skills":["skills/check"]}`+"\n", 0o644)
	reverify2Put(t, packageRoot, "skills/check/SKILL.md", "# Check\n", 0o644)
	before := snapshotProjectTree(t, root)
	const detail = `manifest validation failed: invalid_path at license/pkg/skills/check/SKILL.md: distribution path "license/pkg/skills/check/SKILL.md" occupies "license", which conflicts with "LICENSE" under canonical normalization and Unicode full case folding (including file/directory occupancy); rename the conflicting or unsafe source path and update its declarations before retrying`
	const message = detail + "; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
	textDetail := strings.Replace(detail, "; rename", "\nrename", 1)
	text := "acr migrate: " + textDetail + "\nretry the command.\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues\n"
	for _, dry := range []bool{false, true} {
		for _, structured := range []bool{false, true} {
			args := []string{"migrate", "tessl-plugin", packageRoot, "--acr-only", "--repository", "https://github.com/example/manual"}
			if dry {
				args = append(args, "--dry-run")
			}
			if structured {
				args = append(args, "--json")
			}
			stdout, stderr, exit := hostileRunBinary(t, binary, stateHome, strings.NewReader(""), args...)
			if exit != 1 || stdout != "" {
				t.Fatalf("dry=%t json=%t: exit=%d stdout=%q stderr=%q", dry, structured, exit, stdout, stderr)
			}
			if structured {
				var envelope struct {
					Result struct {
						Blockers []json.RawMessage
						Wrote    bool
					}
					Error struct{ Code, Message, Field string }
				}
				if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
					t.Fatal(err)
				}
				if envelope.Error.Code != "invalid_path" || envelope.Error.Message != message || envelope.Error.Field != "license/pkg/skills/check/SKILL.md" || len(envelope.Result.Blockers) != 0 || envelope.Result.Wrote {
					t.Fatalf("inventory failure became a semantic refusal: %s", stderr)
				}
			} else if stderr != text {
				t.Fatalf("dry=%t: stderr=%q", dry, stderr)
			}
			assertTreeUnchanged(t, before, root, "invalid distribution inventory")
		}
	}
}

func TestProducerOperationalErrorsPreserveBaseGuidance(t *testing.T) {
	binary := journeyBuiltBinary(t)
	for _, tc := range []struct{ code, path, content, reason string }{
		{"transaction_conflict", ".acr-producer-transaction", "occupied", "another migration or interrupted transaction exists; inspect its backups before retrying"},
		{"receipt_conflict", ".acr-producer-migration.json", "{", "invalid receipt; restore the original receipt or source checkout"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			root, stateHome := t.TempDir(), t.TempDir()
			journeyGit(t, root, "init", "-q", "-b", "main")
			reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/manual","version":"1.2.3","skills":["skills/check"]}`+"\n", 0o644)
			reverify2Put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
			reverify2Put(t, root, tc.path, tc.content, 0o644)
			before := snapshotProjectTree(t, root)
			want := tc.reason + "; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
			for _, dry := range []bool{false, true} {
				for _, structured := range []bool{false, true} {
					args := []string{"migrate", "tessl-plugin", root, "--acr-only", "--repository", "https://github.com/example/manual"}
					if dry {
						args = append(args, "--dry-run")
					}
					if structured {
						args = append(args, "--json")
					}
					stdout, stderr, exit := hostileRunBinary(t, binary, stateHome, strings.NewReader(""), args...)
					if exit != 1 || stdout != "" {
						t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
					}
					if structured {
						var envelope struct {
							Result struct {
								Blockers []json.RawMessage
								Wrote    bool
							}
							Error struct{ Code, Message, Field string }
						}
						if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
							t.Fatal(err)
						}
						if envelope.Error.Code != tc.code || envelope.Error.Message != want || envelope.Error.Field != tc.path || len(envelope.Result.Blockers) != 0 || envelope.Result.Wrote {
							t.Fatalf("ordinary failure changed: %s", stderr)
						}
					} else if stderr != humanDiagnostic("migrate", want) {
						t.Fatalf("stderr=%q", stderr)
					}
					assertTreeUnchanged(t, before, root, "ordinary producer error")
				}
			}
		})
	}
}

// offlineMigrationEnv keeps a private-package refusal off GitHub and off the
// operator's credential helpers. The fixture token is not a real credential.
func offlineMigrationEnv(t *testing.T, stateHome string) []string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "offline", http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	return replaceEnv(environmentWith("ACR_STATE_HOME", stateHome), map[string]string{
		"GH_TOKEN":     "fixture-token",
		"GITHUB_TOKEN": "fixture-token",
		"HTTP_PROXY":   proxy.URL,
		"HTTPS_PROXY":  proxy.URL,
		"http_proxy":   proxy.URL,
		"https_proxy":  proxy.URL,
		"NO_PROXY":     "",
		"no_proxy":     "",
	})
}

func replaceEnv(environment []string, values map[string]string) []string {
	skip := make(map[string]bool, len(values))
	for key := range values {
		skip[key] = true
	}
	result := make([]string, 0, len(environment)+len(values))
	for _, item := range environment {
		key, _, _ := strings.Cut(item, "=")
		if skip[key] {
			continue
		}
		result = append(result, item)
	}
	for key, value := range values {
		result = append(result, key+"="+value)
	}
	return result
}

func runProducerBinary(t *testing.T, binary, stateHome string, offlineEnv []string, args ...string) (string, string, int) {
	t.Helper()
	if offlineEnv == nil {
		return hostileRunBinary(t, binary, stateHome, strings.NewReader(""), args...)
	}
	command := exec.Command(binary, args...)
	command.Stdin = strings.NewReader("")
	command.Env = offlineEnv
	return hostileRunCommand(t, command)
}
