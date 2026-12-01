package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

// These shell fixtures are migration input only.
const dispatchPrelude = "#!/bin/sh\ntessl() { printf \"fixture active: %s\\n\" \"$1\"; }\nrintf() { \"$2\" \"$3\"; }\n"
const dispatchOperands = "rintf '%s' 'tessl' 'lint'\n"

func TestProducerTranslatesProvenLocalValidation(t *testing.T) {
	binary := journeyBuiltBinary(t)
	root, state := t.TempDir(), t.TempDir()
	journeyGit(t, root, "init", "-q", "-b", "main")
	reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
	const readme = "# Development\r\n\r\n<div></div>\r\n\r\nFrom the root of the checkout containing this file:\r\n\r\n```sh\r\n  tessl plugin lint .  \r\n```\r\n\r\nRead `.tessl/plugins/example/orbit/skills/check/guide.md`.\r\n"
	const wantReadme = "# Development\r\n\r\n<div></div>\r\n\r\nFrom the root of the checkout containing this file:\r\n\r\n```sh\r\n  acr validate .  \r\n```\r\n\r\nRead `skills/check/guide.md`.\r\n"
	const publicManifest = "https://github.com/example/orbit/blob/main/.tessl-plugin/plugin.json"
	const provenance = "The old package used the `.tessl-plugin` directory.\nOriginally distributed with [`tessl`](https://github.com/example/orbit).\nHistorical source: <" + publicManifest + ">.\n"
	const guide = provenance + "\nRun `tessl plugin lint` from the root of the checkout containing this file.\n\nFor the other checks, use the separate demo clone.\n\nRun `tessl plugin lint .` from the root of the checkout containing this file.\n"
	const wantGuide = provenance + "\nRun `acr validate .` from the root of the checkout containing this file.\n\nFor the other checks, use the separate demo clone.\n\nRun `acr validate .` from the root of the checkout containing this file.\n"
	const script = `#!/bin/sh

# Previous bootstrap used tessl install example/tools
: > "$ACR_STATE_HOME/fixture-was-run"
printf '%s\n' ! /usr/local/bin/tessl
printf '%s\n' env -u QA_DEMO tessl
printf '%s\n' '; ! /usr/local/bin/tessl frobnicate'
printf '%s\n' '; env -u QA_DEMO tessl frobnicate'
printf '%s\n' "escaped \" quote; env -u QA_DEMO tessl install example/tools"
printf '%s\n' 'first line
env -u QA_DEMO tessl frobnicate'
env -u FIRST -u tessl /usr/bin/printf '%s' fixture
exec /usr/bin/env -u FIRST -u 'tessl' /usr/bin/printf '%s' fixture
2>tessl printf '%s' fixture
sudo -u 'tessl' /usr/bin/printf '%s' 'tessl plugin lint .'
sh -eu -c 'printf "%s\n" "$0" "$1"' 'tessl helper label' 'tessl example label'
printf '%s\n' "\$(tessl plugin lint .)"
sh -eu -c 'printf "%s" "tessl install example/orbit"'
sh -eu -c "printf '%s' \"tessl install example/orbit\""
env -S 'printf %s "tessl install example/orbit"'
# An old command was tessl install example/orbit.
sudo -g tessl /usr/bin/printf '%s' 'tessl install example/orbit'
sh -n -c 'tessl install example/orbit'
sh -enc "tessl plugin lint ."
sh -euc 'printf "%s" "tessl install example/orbit"'
env -S'printf %s' 'tessl install example/orbit'
env --split-string='MODE=demo printf %s' 'tessl install example/orbit'
` + "# Historical source: " + publicManifest + "\n: builtin\nprintf '%s\\n' 'tessl.json' '" + publicManifest + "'\nPATH=./fixture\n/usr/bin/printf '%s' 'tessl.json'\n"
	const python = "# Historical source: " + publicManifest + "\r\nlabel = 'fixture'\r\n"
	const config = "{\n  \"include\": [\".\\u002fskills/check\", \"tools/tessl.json-fixtures\"],\n  \"pythonVersion\": \"3.12\"\n}\n"
	const printExamples = `#!/bin/sh
printf 'Example: tessl plugin lint .\n'
printf '%s\n' 'Example: tessl plugin lint .'
env -S "printf 'Example: tessl plugin lint .'"
`
	const bashHelper = "#!/bin/bash\n# Formerly ran tessl plugin lint .\n:\n"
	const envBashHelper = "#!/usr/bin/env bash\r\n# Formerly ran tessl plugin lint .\r\n:\r\n"
	const fence = "```sh\np\\\nrintf '%s' 'tessl' 'lint'\n```"
	const image = "![Screenshot of `te'ssl' frobnicate`](sample.png)"
	examples := image + "\n\n" + fence + "\n\n   " + strings.ReplaceAll(fence, "\n", "\n   ") +
		"\n\n- Example:\n\n  " + strings.ReplaceAll(fence, "\n", "\n  ") + "\n"
	crlfExamples := strings.ReplaceAll(examples, "\n", "\r\n")
	const payloadCR = "~~~sh\r\nte\\\r\r\nssl frobnicate\r\n~~~\r\n"
	files := []struct {
		name, before, after string
		mode                os.FileMode
	}{
		{"README.md", readme, wantReadme, 0o640},
		{"docs/examples.md", examples, examples, 0o640},
		{"docs/examples-crlf.md", crlfExamples, crlfExamples, 0o640},
		{"docs/payload-cr.md", payloadCR, payloadCR, 0o640},
		{"skills/check/guide.md", guide, wantGuide, 0o644},
		{"skills/check/SKILL.md", "# Check\n", "# Check\n", 0o644},
		{".gitignore", "# Previously used tessl install example/tools\n.tessl/config\n", "# Previously used tessl install example/tools\n.tessl/config\n", 0o644},
		{"pyrightconfig.json", config, config, 0o644},
		{"tools/tessl.json-fixtures/sample.py", "print('ok')\n", "print('ok')\n", 0o644},
		{"skills/check/check.sh", dispatchPrelude + "p\\\n" + dispatchOperands, dispatchPrelude + "p\\\n" + dispatchOperands, 0o755},
		{"skills/check/run.sh", script, script, 0o755},
		{"skills/check/print-examples", printExamples, printExamples, 0o755},
		{"skills/check/bash-helper", bashHelper, bashHelper, 0o755},
		{"skills/check/env-bash-helper", envBashHelper, envBashHelper, 0o755},
		{"skills/check/provenance.py", python, python, 0o640},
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
	stateBefore := snapshotProjectTree(t, state)
	preview := run(true)
	assertTreeUnchanged(t, before, root, "local validation preview")
	assertTreeUnchanged(t, stateBefore, state, "local validation preview left no local state")
	applied := run(false)
	if _, err := os.Stat(filepath.Join(state, "fixture-was-run")); !os.IsNotExist(err) {
		t.Fatalf("fixture execution marker: %v", err)
	}
	assertTreeUnchanged(t, stateBefore, state, "local validation apply left no local state")
	wantPublished := []string{"agent-plugin.yaml", "skills/check/SKILL.md", "skills/check/bash-helper", "skills/check/check.sh", "skills/check/env-bash-helper", "skills/check/guide.md", "skills/check/print-examples", "skills/check/provenance.py", "skills/check/run.sh"}
	if preview.Wrote || !applied.Wrote || len(preview.Blockers)+len(applied.Blockers) != 0 ||
		!reflect.DeepEqual(preview.Changes, applied.Changes) || !slices.Equal(preview.PublishedFiles, applied.PublishedFiles) ||
		!slices.Equal(applied.PublishedFiles, wantPublished) {
		t.Fatalf("preview and apply disagree: preview=%+v applied=%+v", preview, applied)
	}
	for _, file := range files {
		assertFileBody(t, root, file.name, file.after)
		assertCleanMode(t, root, file.name, file.mode)
		var count int
		for _, change := range applied.Changes {
			if change.Path != file.name {
				continue
			}
			count++
			if file.before == file.after || change.Operation != "modify" || change.Before != file.before || change.After != file.after {
				t.Fatalf("unexpected delta for %s", file.name)
			}
		}
		if file.before != file.after && count != 1 {
			t.Fatalf("expected one exact delta for %s, got %d", file.name, count)
		}
	}
	settled := snapshotProjectTree(t, root)
	validate := exec.Command(binary, "validate", ".")
	validate.Dir = root
	validate.Env = environmentWith("ACR_STATE_HOME", state)
	stdout, stderr, exit := hostileRunCommand(t, validate)
	if exit != 0 || stderr != "" || !strings.Contains(stdout, "Package example/orbit@1.2.3 is valid with 9 distribution files.") {
		t.Fatalf("translated command: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
	for _, dry := range []bool{true, false} {
		replay := run(dry)
		if !replay.Current || replay.Wrote || len(replay.Changes) != 0 {
			t.Fatalf("rerun is not inert: %+v", replay)
		}
		assertTreeUnchanged(t, settled, root, "validation and rerun")
		assertTreeUnchanged(t, stateBefore, state, "validation and rerun left no local state")
	}
	if err := os.Remove(filepath.Join(root, "skills/check/SKILL.md")); err != nil {
		t.Fatal(err)
	}
	missing := snapshotProjectTree(t, root)
	validate = exec.Command(binary, "validate", ".", "--json")
	validate.Dir = root
	validate.Env = environmentWith("ACR_STATE_HOME", state)
	stdout, stderr, exit = hostileRunCommand(t, validate)
	if exit != 1 || stdout != "" || !strings.Contains(stderr, `"code":"path_not_found"`) {
		t.Fatalf("translated validation with missing skill: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
	assertTreeUnchanged(t, missing, root, "refused validation")
	assertTreeUnchanged(t, stateBefore, state, "refused validation left no local state")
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
			put("README.md", "Run `tessl plugin lint .`.\n\nRun `tessl plugin lint .` from the root of the checkout containing this file.\n", "line 1: "+unsupported+"; line 3: "+unsupported)
		} else {
			put("README.md", "# Check\n\nRun `tessl plugin lint` from the root of the checkout containing this file.\n\nSee [`tessl`](https://github.com/example/orbit).\n\nRun `tessl plugin lint \"$PACKAGE\"`.\nRun `tessl customize-example`.\nRun `tessl install example/orbit`.\nRun `tessl skill lint skills/check`.\nRun `tessl lint`.\nRun `tessl plugin publish`.\nRun `tessl review run`.\n",
				"line 7: Tessl plugin lint has an unresolved validation target; line 8: "+custom+"; line 9: "+install+"; line 10: Tessl skill lint checks a skill, not the whole package validated by acr validate; line 11: Tessl lint has no established whole-package validation contract; line 12: Tessl hosted publication has no local validation equivalent; line 13: Tessl hosted checks or review policy have no local validation equivalent")
			put("pyrightconfig.json", "{\"include\":[\"skills/check\"],\n\"sample\":\"tessl.json\"}\n", "line 2: Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)")
			put("skills/check/examples.md", "```sh\ntessl plugin lint\n```\n\nFrom the root of the checkout containing this file:\n```sh\ntessl plugin lint . | consume\n```\n\nFrom the root of the checkout containing this file:\n```text\ntessl plugin lint\n```\n\n<!--\n\nRun `tessl plugin lint` from the root of the checkout containing this file.\n\n-->\n",
				"line 2: "+unsupported+"; line 7: "+unsupported+"; line 12: "+unsupported+"; line 17: "+unsupported)
			put("skills/check/restore.py", "print('tessl install example/orbit')\n", "line 1: "+install)
			put("skills/check/sample.sh", "#!/bin/sh\n# Old setup used tessl install example/orbit\ncat <<'END'\n# tessl install example/orbit\nEND\n", "line 4: "+install)
		}
		assertProducerInstructionRefusal(t, binary, root, source, state, want, "$PACKAGE", "customize-example")
	}
}

func TestProducerRefusesNonDirectOutputWithoutWrites(t *testing.T) {
	binary := journeyBuiltBinary(t)
	root, state := t.TempDir(), t.TempDir()
	journeyGit(t, root, "init", "-q", "-b", "main")
	reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
	reverify2Put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
	const path = "skills/check/output.sh"
	reverify2Put(t, root, path, `#!/bin/sh
printf '%s' 'tessl label'
printf 'tessl label' >fixture-output
printf '%s' "$(printf '%s' 'tessl label')"
2>tessl printf '%s' 'tessl label'
sh -c 'printf "%s" "$1"' fixture 'tessl label' >fixture-output
printf '%s' 'tessl label'
MODE='tessl label'
`, 0o755)
	var reasons []string
	for _, line := range []int{3, 4, 5, 6, 8} {
		reasons = append(reasons, fmt.Sprintf("line %d: literal Tessl command evidence has an unresolved execution context", line))
	}
	assertProducerInstructionRefusal(t, binary, root, root, state, []producerconvert.Blocker{{Path: path, Reason: strings.Join(reasons, "; ")}}, "fixture-output", "tessl label")
}

func TestProducerRefusesAmbiguousLiteralInstructions(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const unsupported = "Tessl plugin lint is not a proven standalone validation of the selected repository-root package"
	const unresolved = "Tessl plugin lint has an unresolved validation target"
	const install = "Tessl install leaves source identity, version selection and materialization unresolved"
	const custom = "unknown or custom Tessl command has no established ACR command contract"
	const metadata = "retired .tessl-plugin directory access has an unresolved metadata dependency"
	const lint = "Tessl lint has no established whole-package validation contract"
	const dynamic = "Tessl operation is selected at runtime and has no established ACR command contract"
	const stateDependency = "Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"
	const publicManifest = "https://github.com/example/orbit/blob/main/.tessl-plugin/plugin.json"
	const inline = "Try `te'ssl'\nfrobnicate`.\nTry `te'ssl'\n\"$OPERATION\"`.\nTry `tessl plugin\nlint \"$TARGET\"`.\n"
	const inlineReasons = "line 1: " + custom + "; line 3: " + dynamic + "; line 5: " + unresolved
	const splitCustom = "- ~~~sh\n  te\\\n  ssl frobnicate\n  ~~~\n"
	for _, tc := range []struct {
		name, path, body, reason string
		mode                     os.FileMode
	}{
		{"LF inline commands", "README.md", inline, inlineReasons, 0o644},
		{"CRLF inline commands", "README.md", strings.ReplaceAll(inline, "\n", "\r\n"), inlineReasons, 0o644},
		{"visible link label", "README.md", "[Screenshot of `te'ssl' frobnicate`](sample.png)\n", "line 1: " + custom, 0o640},
		{"LF list fence exposes custom command", "README.md", splitCustom, "line 2: " + custom, 0o640},
		{"CRLF list fence exposes custom command", "README.md", strings.ReplaceAll(splitCustom, "\n", "\r\n"), "line 2: " + custom, 0o640},
		{"indented fence changes utility", "README.md", "   ~~~sh\n   printf\\\n   handler '%s' 'tessl' 'lint'\n   ~~~\n", "line 3: " + lint, 0o640},
		{"CRLF fence with retired metadata operand", "README.md", "~~~sh\r\ncat \\\r\n'.tessl-plugin'/plugin.json\r\n~~~\r\n", "line 3: " + metadata, 0o640},
		{"incomplete CRLF fence cannot prove output", "README.md", "~~~sh\r\np\\\r\nrintf '%s' 'tessl' 'lint'\r\n", "line 3: " + lint, 0o640},
		{"multiline metadata operand", "README.md", "Run `cat\n'.tessl-plugin'/plugin.json`.\n", "line 2: " + metadata, 0o644},
		{"single-line metadata operand", "README.md", "Run `cat '.tessl-plugin'/plugin.json`.\n", "line 1: " + metadata, 0o644},
		{"assembled root command", "README.md", "Run `te'ssl' frobnicate` from the root of the checkout containing this file.\n", "line 1: " + custom, 0o644},
		{"plain root command", "README.md", "Run `tessl frobnicate` from the root of the checkout containing this file.\n", "line 1: " + custom, 0o644},
		{"backslash CRLF before dispatch", "skills/check/check.sh", dispatchPrelude + "p\\\r\n" + dispatchOperands, "line 5: " + lint, 0o755},
		{"explicit dispatch", "skills/check/check.sh", dispatchPrelude + dispatchOperands, "line 4: " + lint, 0o755},
		{"env wrapper", "skills/check/helper.sh", "#!/bin/sh\nenv MODE=demo tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"env unset operand", "skills/check/helper.sh", "#!/bin/sh\nenv -u QA_DEMO tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"repeated env unset operands", "skills/check/helper.sh", "#!/bin/sh\nenv -u FIRST -u SECOND tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"absolute env with an unset operand", "skills/check/helper.sh", "#!/bin/sh\n/usr/bin/env -u QA_DEMO tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"exec env with an unset operand", "skills/check/helper.sh", "#!/bin/sh\nexec env -u QA_DEMO tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"negated wrapper chain after a literal separator", "skills/check/helper.sh", "#!/bin/sh\nprintf '%s' '; fixture'; ! exec /usr/bin/env -u 'tessl' --unset SECOND -- MODE=demo /usr/local/bin/tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"continued wrapper chain", "skills/check/helper.sh", "#!/bin/sh\r\ncommand env -u FIRST \\\r\n -u SECOND tessl frobnicate\r\n", "line 3: " + custom, 0o755},
		{"multiple wrappers with literal assignment", "skills/check/helper.sh", "#!/bin/sh\nexec env -i MODE='demo package' /usr/local/bin/tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"absolute executable", "skills/check/helper.sh", "#!/bin/sh\n/usr/local/bin/tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"negated absolute executable", "skills/check/helper.sh", "#!/bin/sh\n! /usr/local/bin/tessl frobnicate\n", "line 2: " + custom, 0o755},
		{"quoted absolute executable", "skills/check/helper.sh", "#!/bin/sh\n\"/a directory/bin/tessl\" frobnicate\n", "line 2: " + custom, 0o755},
		{"wrapped supported operation", "skills/check/helper.sh", "#!/bin/sh\nenv MODE=demo tessl plugin lint .\n", "line 2: " + unsupported, 0o755},
		{"leading output descriptor", "skills/check/helper.sh", "#!/bin/sh\n2>/dev/null tessl plugin lint .\n", "line 2: " + unsupported, 0o755},
		{"leading input descriptor", "skills/check/helper.sh", "#!/bin/sh\n0</dev/null tessl install example/orbit\n", "line 2: " + install, 0o755},
		{"descriptor duplication and continuation", "skills/check/helper.sh", "#!/bin/sh\n2>&1 \\\n tessl install example/orbit\n", "line 3: " + install, 0o755},
		{"sudo user operand", "skills/check/helper.sh", "#!/bin/sh\nsudo -u root tessl plugin lint .\n", "line 2: " + unsupported, 0o755},
		{"chained sudo user operand", "skills/check/helper.sh", "#!/bin/sh\n/usr/bin/sudo -u 'tessl' env MODE=demo tessl install example/orbit\n", "line 2: " + install, 0o755},
		{"shell flags before literal code", "skills/check/helper.sh", "#!/bin/sh\nsh -eu -c 'tessl plugin lint .'\n", "line 2: " + unsupported, 0o755},
		{"multiline literal shell code", "skills/check/helper.sh", "#!/bin/sh\nsh -e -u -c 'printf \"%s\" \"tessl install example/orbit\"\ntessl install example/orbit'\n", "line 3: " + install, 0o755},
		{"continued double-quoted shell code", "skills/check/helper.sh", "#!/bin/sh\nsh -eu -c \"\\\n\\\"/usr/local/bin/tessl\\\" install example/orbit\"\n", "line 3: " + install, 0o755},
		{"env literal split string", "skills/check/helper.sh", "#!/bin/sh\nenv -S 'tessl install example/orbit'\n", "line 2: " + install, 0o755},
		{"grouped interpreter flags", "skills/check/helper.sh", "#!/bin/sh\nsh -euc 'tessl plugin lint .'\nsh -euc 'tessl install example/orbit'\n", "line 2: " + unsupported + "; line 3: " + install, 0o755},
		{"syntax check with parent-shell expansion", "skills/check/helper.sh", "#!/bin/sh\nsh -n -c \"$(tessl install example/orbit)\"\n", "line 2: " + install, 0o755},
		{"interactive shell does not prove no-execute", "skills/check/helper.sh", "#!/bin/sh\nsh -inc 'tessl install example/orbit'\n", "line 2: " + install, 0o755},
		{"unknown shell option does not prove no-execute", "skills/check/helper.sh", "#!/bin/sh\nsh -nc +n 'tessl install example/orbit'\n", "line 2: " + install, 0o755},
		{"sudo group operand", "skills/check/helper.sh", "#!/bin/sh\nsudo -g wheel tessl plugin lint .\n", "line 2: " + unsupported, 0o755},
		{"attached env split string", "skills/check/helper.sh", "#!/bin/sh\nenv -S'tessl install example/orbit'\n", "line 2: " + install, 0o755},
		{"env split string with assignment and command", "skills/check/helper.sh", "#!/bin/sh\nenv -S 'MODE=demo tessl install example/orbit'\n", "line 2: " + install, 0o755},
		{"env split assignment followed by argv", "skills/check/helper.sh", "#!/bin/sh\nenv -S 'MODE=demo' tessl install example/orbit\n", "line 2: " + install, 0o755},
		{"env split executable followed by argv", "skills/check/helper.sh", "#!/bin/sh\nenv -S tessl install example/orbit\n", "line 2: " + install, 0o755},
		{"long env split string with combined argv", "skills/check/helper.sh", "#!/bin/sh\nenv --split-string='MODE=demo\n \"/a directory/te\"ssl' install example/orbit\n", "line 3: " + install, 0o755},
		{"unknown wrapper after inert text", "skills/check/helper.sh", "#!/bin/sh\nprintf '%s' 'tessl install example/orbit'; launch --opaque '/opt/tools/te'ssl install example/orbit\nlaunch --operand=tessl\n", "line 2: " + install + "; line 3: literal Tessl command evidence has an unresolved execution context", 0o755},
		{"local launcher has no printf contract", "skills/check/helper.sh", "#!/bin/sh\n./tools/printf '%s' 'tessl install example/orbit'\n", "line 2: " + install, 0o755},
		{"active line in bash helper", "skills/check/helper", "#!/bin/bash\nprintf 'Example: tessl plugin lint .\\n'\ntessl plugin lint .\n", "line 3: " + unsupported, 0o755},
		{"active line in env bash helper", "skills/check/helper", "#!/usr/bin/env bash\r\nprintf 'Example: tessl plugin lint .\\n'\r\ntessl plugin lint .\r\n", "line 3: " + unsupported, 0o755},
		{"interpreter argument is not an exact header", "skills/check/helper", "#!/usr/bin/env bash -e\n# Formerly ran tessl plugin lint .\n:\n", "line 2: " + unsupported, 0o755},
		{"variable print format", "skills/check/helper.sh", "#!/bin/sh\nprintf \"$FORMAT\" 'Example: tessl plugin lint .'\n", "line 2: " + unsupported, 0o755},
		{"unsupported print conversion", "skills/check/helper.sh", "#!/bin/sh\nprintf 'Example: tessl plugin lint . %d\\n' 1\n", "line 2: " + unsupported, 0o755},
		{"local printf has no format contract", "skills/check/helper.sh", "#!/bin/sh\nprintf() { :; }\nprintf 'Example: tessl plugin lint .\\n'\n", "line 3: " + unsupported, 0o755},
		{"manifest name in a fixed format", "skills/check/helper.sh", "#!/bin/sh\nprintf 'tessl.json'\n", "line 2: " + stateDependency, 0o755},
		{"command example and state reference in a fixed format", "skills/check/helper.sh", "#!/bin/sh\nprintf 'Example: tessl plugin lint .\nReference: tessl.json'\n", "line 3: " + stateDependency, 0o755},
		{"unavailable interpreter script", "skills/check/helper.sh", "#!/bin/sh\nsh -- missing.sh 'tessl fixture label'\n", "line 2: literal Tessl command evidence has an unresolved execution context", 0o755},
		{"continued target", "skills/check/helper.sh", "#!/bin/sh\ntessl \\\n  plugin lint \"$TARGET\"\n", "line 2: " + unresolved, 0o755},
		{"target after option terminator", "skills/check/helper.sh", "#!/bin/sh\ntessl plugin lint -- \"$TARGET\"\n", "line 2: " + unresolved, 0o755},
		{"runtime-selected operation", "skills/check/helper.sh", "#!/bin/sh\ntessl \"$OPERATION\"\n", "line 2: " + dynamic, 0o755},
		{"fixed unsupported target", "skills/check/helper.sh", "#!/bin/sh\ntessl plugin lint 'fixture/$TARGET'\n", "line 2: " + unsupported, 0o755},
		{"unresolved target", "skills/check/helper.sh", "#!/bin/sh\ntessl plugin lint \"fixture/$TARGET\"\n", "line 2: " + unresolved, 0o755},
		{"quoted inline skill validation", "README.md", "# Check\n\nRun `tessl \"skill\" 'lint' skills/check/example-skill`.\n", "line 3: Tessl skill lint checks a skill, not the whole package validated by acr validate", 0o644},
		{"local redirection retains both manifest references", "skills/check/helper.sh", "#!/bin/sh\nprintf '%s' 'tessl.json' > tessl.json\n", "line 2: " + stateDependency + "; line 2: " + stateDependency, 0o755},
		{"opaque command before explicit print", "skills/check/helper.sh", "#!/bin/sh\nfixture-step\n/usr/bin/printf '%s' 'tessl.json'\n", "line 3: " + stateDependency, 0o755},
		{"unsupported grammar before decoded print data", "skills/check/helper.sh", "#!/bin/sh\n: | :\nprintf '%s' 'te'ssl.json\n", "line 3: " + stateDependency, 0o755},
		{"Python local state beside proven provenance", "skills/check/provenance.py", "# Historical source: " + publicManifest + "\r\nlabel = 'tessl.json'\r\n", "line 2: " + stateDependency, 0o640},
		{"literal substitution", "skills/check/helper.sh", "#!/bin/sh\nprintf '%s' \"$(tessl frobnicate)\"\n", "line 2: " + custom, 0o755},
		{"literal shell passed to an interpreter", "skills/check/helper.sh", "#!/bin/sh\nsh -c 'tessl frobnicate'\n", "line 2: " + custom, 0o755},
		{"foreign root", "README.md", "# Demo\n\nHere, the repository refers to a separate Tessl demo clone.\n\nFrom the repository root:\n\n```sh\ntessl plugin lint .\n```\n", "line 8: " + unsupported, 0o644},
		{"foreign root inline", "README.md", "First switch to the demo checkout.\n\nRun `tessl plugin lint` from the checkout root.\n", "line 3: " + unsupported, 0o644},
		{"foreign root defined later", "README.md", "Run `tessl plugin lint .` from the repository root.\n\nHere the repository root is a separate demo clone, not this checkout.\n", "line 1: " + unsupported, 0o644},
		{"foreign root in opening title", "README.md", "# The repository root is a separate demo clone, not this checkout\n\nFrom the repository root:\n```sh\ntessl plugin lint .\n```\n", "line 5: " + unsupported, 0o644},
		{"foreign root in skill title", "skills/check/guide.md", "# Run these checks in the separate demo checkout\n\nFrom the repository root:\n```sh\ntessl plugin lint .\n```\n", "line 5: " + unsupported, 0o644},
		{"foreign root in HTML", "skills/check/guide.md", "<div>For the instructions below, the repository means a separate demo checkout.</div>\n\nFrom the repository root:\n```sh\ntessl plugin lint .\n```\n", "line 5: " + unsupported, 0o644},
		{"foreign root in preceding fence", "skills/check/guide.md", "```sh\ncd ../demo\n```\n\nFrom the repository root:\n```sh\ntessl plugin lint .\n```\n", "line 7: " + unsupported, 0o644},
		{"raw HTML until blank line", "README.md", "<div></div>\nFrom the repository root:\n```sh\ntessl plugin lint .\n```\n", "line 4: " + unsupported, 0o644},
		{"explicit anchor in raw HTML", "README.md", "<div></div>\nFrom the root of the checkout containing this file:\n```sh\ntessl plugin lint .\n```\n", "line 4: " + unsupported, 0o644},
		{"exact command tokens", "README.md", "# Check\n\nRun `tessl install2`.\n\nRun `tessl plugin lint2`.\n", "line 3: " + custom + "; line 5: " + custom, 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, state := t.TempDir(), t.TempDir()
			journeyGit(t, root, "init", "-q", "-b", "main")
			reverify2Put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
			reverify2Put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
			reverify2Put(t, root, tc.path, tc.body, tc.mode)
			assertProducerInstructionRefusal(t, binary, root, root, state, []producerconvert.Blocker{{Path: tc.path, Reason: tc.reason}}, "$TARGET", "$OPERATION", "fixture-step", "frobnicate", "install2", "lint2", "fixture label", "skills/check/example-skill", "tessl.json", publicManifest)
		})
	}
}

func assertProducerInstructionRefusal(t *testing.T, binary, root, source, state string, want []producerconvert.Blocker, redacted ...string) {
	t.Helper()
	before := snapshotProjectTree(t, root)
	stateBefore := snapshotProjectTree(t, state)
	var wantText strings.Builder
	fmt.Fprintf(&wantText, "acr migrate: %d file(s) need manual migration; see the list below\nClean conversion refused before writes:\n", len(want))
	for _, blocker := range want {
		fmt.Fprintf(&wantText, "  %s: %s\n", blocker.Path, blocker.Reason)
	}
	wantText.WriteString("Migrate every listed file manually with your own agent in your own sandbox, then rerun deterministic conversion. ACR does not run agents.\n")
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
			if exit != 1 || stdout != "" {
				t.Fatalf("dry=%t json=%t: exit=%d stdout=%q stderr=%q", dry, asJSON, exit, stdout, stderr)
			}
			for _, value := range redacted {
				if strings.Contains(stderr, value) {
					t.Fatalf("refusal exposed source text: %s", stderr)
				}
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
			} else if stderr != wantText.String() {
				t.Fatalf("unexpected text refusal: %s\nwant: %s", stderr, wantText.String())
			}
			assertTreeUnchanged(t, before, root, "unsupported instructions left no edits, receipt or transaction")
			assertTreeUnchanged(t, stateBefore, state, "unsupported instructions left no local state")
		}
	}
}
