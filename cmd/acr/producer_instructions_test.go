package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

func TestProducerTranslatesProvenLocalValidation(t *testing.T) {
	binary := journeyBuiltBinary(t)
	root, state := t.TempDir(), t.TempDir()
	journeyGit(t, root, "init", "-q", "-b", "main")
	reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
	const readme = "# Development\r\n\r\nFrom the repository root:\r\n\r\n```sh\r\n  tessl plugin lint .  \r\n```\r\n\r\nRead `.tessl/plugins/example/orbit/skills/check/guide.md`.\r\n"
	const wantReadme = "# Development\r\n\r\nFrom the repository root:\r\n\r\n```sh\r\n  acr validate .  \r\n```\r\n\r\nRead `skills/check/guide.md`.\r\n"
	const provenance = "Originally distributed with [`tessl`](https://github.com/example/orbit).\n"
	const guide = provenance + "\nRun `tessl plugin lint` from the checkout root to validate the package.\n"
	const wantGuide = provenance + "\nRun `acr validate .` from the checkout root to validate the package.\n"
	const config = "{\n  \"include\": [\".\\u002fskills/check\", \"tools/tessl.json-fixtures\"],\n  \"pythonVersion\": \"3.12\"\n}\n"
	files := []struct {
		name, before, after string
		mode                os.FileMode
	}{
		{"README.md", readme, wantReadme, 0o640},
		{"skills/check/guide.md", guide, wantGuide, 0o644},
		{"skills/check/SKILL.md", "# Check\n", "# Check\n", 0o644},
		{".gitignore", "# Previously used tessl install example/tools\n.tessl/config\n", "# Previously used tessl install example/tools\n.tessl/config\n", 0o644},
		{"pyrightconfig.json", config, config, 0o644},
		{"tools/tessl.json-fixtures/sample.py", "print('ok')\n", "print('ok')\n", 0o644},
		{"skills/check/run.sh", "#!/bin/sh\n\n# Previous bootstrap used tessl install example/tools\nprintf '%s\\n' ok\n", "#!/bin/sh\n\n# Previous bootstrap used tessl install example/tools\nprintf '%s\\n' ok\n", 0o755},
	}
	for _, file := range files {
		reverify2Put(t, root, file.name, file.before, file.mode)
	}
	args := []string{"migrate", "tessl-plugin", root, "--acr-only", "--repository", "https://github.com/example/orbit", "--json"}
	run := func(dry bool) producerconvert.Report {
		t.Helper()
		command := slices.Clone(args)
		if dry {
			command = append(command, "--dry-run")
		}
		stdout, stderr, exit := hostileRunBinary(t, binary, state, strings.NewReader(""), command...)
		var response struct{ Result producerconvert.Report }
		if exit != 0 || stderr != "" || json.Unmarshal([]byte(stdout), &response) != nil {
			t.Fatalf("dry=%v: exit=%d stdout=%s stderr=%s", dry, exit, stdout, stderr)
		}
		return response.Result
	}
	before := snapshotProjectTree(t, root)
	preview := run(true)
	assertTreeUnchanged(t, before, root, "local validation preview")
	applied := run(false)
	if preview.Wrote || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
		t.Fatalf("preview and apply disagree: preview=%+v applied=%+v", preview, applied)
	}
	for _, file := range files {
		assertFileBody(t, root, file.name, file.after)
		assertCleanMode(t, root, file.name, file.mode)
		found := slices.ContainsFunc(applied.Changes, func(change producerconvert.Change) bool {
			return change.Path == file.name && change.Operation == "modify" && change.Before == file.before && change.After == file.after
		})
		if found != (file.before != file.after) {
			t.Fatalf("delta for %s does not match its exact before/after bytes", file.name)
		}
	}
	settled := snapshotProjectTree(t, root)
	validate := exec.Command(binary, "validate", ".")
	validate.Dir = root
	validate.Env = environmentWith("ACR_STATE_HOME", state)
	stdout, stderr, exit := hostileRunCommand(t, validate)
	if exit != 0 || stderr != "" || !strings.Contains(stdout, "Package example/orbit@1.2.3 is valid with 4 distribution files.") {
		t.Fatalf("translated command: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
	for _, dry := range []bool{true, false} {
		replay := run(dry)
		if !replay.Current || replay.Wrote || len(replay.Changes) != 0 {
			t.Fatalf("rerun is not inert: %+v", replay)
		}
		assertTreeUnchanged(t, settled, root, "validation and rerun")
	}
}

func TestProducerRefusesUnprovenInstructionsWithoutWrites(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const unsupported = "Tessl plugin lint is not a proven standalone validation of the selected repository-root package"
	const install = "Tessl install leaves source identity, version selection and materialization unresolved"
	const custom = "unknown or custom Tessl command has no established ACR command contract"
	for _, nested := range []bool{false, true} {
		root, state := t.TempDir(), t.TempDir()
		journeyGit(t, root, "init", "-q", "-b", "main")
		source := root
		if nested {
			source = filepath.Join(root, "plugins/orbit")
		}
		reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
		reverify2Put(t, source, "skills/check/SKILL.md", "# Check\n", 0o644)
		var want []producerconvert.Blocker
		put := func(name, body, reason string) {
			t.Helper()
			reverify2Put(t, source, name, body, 0o644)
			relative, err := filepath.Rel(root, filepath.Join(source, name))
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, producerconvert.Blocker{Path: filepath.ToSlash(relative), Reason: reason})
		}
		if nested {
			put("README.md", "Run `tessl plugin lint .`.\n\nRun `tessl plugin lint .` from the repository root.\n", "line 1: "+unsupported+"; line 3: "+unsupported)
		} else {
			put("README.md", "# Check\n\nRun `tessl plugin lint` from the repository root.\n\nSee [`tessl`](https://github.com/example/orbit).\n\nRun `tessl plugin lint \"$PACKAGE\"`.\nRun `tessl customize-example`.\nRun `tessl install example/orbit`.\nRun `tessl skill lint skills/check`.\nRun `tessl lint`.\nRun `tessl plugin publish`.\nRun `tessl review run`.\n",
				"line 7: Tessl plugin lint has an unresolved validation target; line 8: "+custom+"; line 9: "+install+"; line 10: Tessl skill lint checks a skill, not the whole package validated by acr validate; line 11: Tessl lint has no established whole-package validation contract; line 12: Tessl hosted publication has no local validation equivalent; line 13: Tessl hosted checks or review policy have no local validation equivalent")
			put("pyrightconfig.json", "{\"include\":[\"skills/check\"],\n\"sample\":\"tessl.json\"}\n", "line 2: Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)")
			put("skills/check/examples.md", "```sh\ntessl plugin lint\n```\n\nFrom the repository root:\n```sh\ntessl plugin lint . | consume\n```\n\nFrom the repository root:\n```text\ntessl plugin lint\n```\n\n<!--\n\nRun `tessl plugin lint` from the repository root.\n\n-->\n",
				"line 2: "+unsupported+"; line 7: "+unsupported+"; line 12: "+unsupported+"; line 17: "+unsupported)
			put("skills/check/restore.py", "print('tessl install example/orbit')\n", "line 1: "+install)
			put("skills/check/sample.sh", "#!/bin/sh\n# Old setup used tessl install example/orbit\ncat <<'END'\n# tessl install example/orbit\nEND\n", "line 4: "+install)
		}
		before := snapshotProjectTree(t, root)
		for _, dry := range []bool{true, false} {
			args := []string{"migrate", "tessl-plugin", source, "--acr-only", "--repository", "https://github.com/example/orbit"}
			if dry {
				args = append(args, "--dry-run")
			}
			for _, asJSON := range []bool{false, true} {
				command := slices.Clone(args)
				if asJSON {
					command = append(command, "--json")
				}
				stdout, stderr, exit := hostileRunBinary(t, binary, state, strings.NewReader(""), command...)
				if exit != 1 || stdout != "" || strings.Contains(stderr, "$PACKAGE") || strings.Contains(stderr, "customize-example") {
					t.Fatalf("refusal: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
				}
				if asJSON {
					var response struct {
						Result producerconvert.Report
						Error  struct{ Code string }
					}
					if err := json.Unmarshal([]byte(stderr), &response); err != nil || response.Error.Code != "unsupported_semantic_conversion" ||
						response.Result.Wrote || len(response.Result.Changes) != 0 || !reflect.DeepEqual(response.Result.Blockers, want) {
						t.Fatalf("unexpected JSON refusal: %s (decode err %v)\nwant blockers: %+v", stderr, err, want)
					}
				} else {
					for _, blocker := range want {
						if !strings.Contains(stderr, "  "+blocker.Path+": "+blocker.Reason+"\n") {
							t.Fatalf("missing text refusal for %+v in %s", blocker, stderr)
						}
					}
				}
				assertTreeUnchanged(t, before, root, "unsupported instructions left no edits, receipt or transaction")
			}
		}
	}
}
