package main

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

const directoryMount = ".tessl/plugins/legacy/orbit"
const directoryRule = "---\nalwaysApply: false\napplyTo: \"skills/alpha/**, samples/? — when checking the sample\"\n---\n"

func directoryProducer(t *testing.T, selected string) (root, source string) {
	t.Helper()
	root = t.TempDir()
	journeyGit(t, root, "init", "-q", "-b", "main")
	source = filepath.Join(root, selected)
	reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["skills/alpha","skills/alphabet","skills/tessl-helper"],"rules":["rules/scope.md"]}`, 0o644)
	for _, skill := range []string{"alpha", "alphabet", "tessl-helper"} {
		reverify2Put(t, source, "skills/"+skill+"/SKILL.md", "---\nname: "+skill+"\ndescription: Synthetic directory fixture.\n---\n# Example\n", 0o644)
	}
	reverify2Put(t, source, "skills/alpha/bin/run.py", "print('orbital test')\n", 0o755)
	reverify2Put(t, source, "rules/scope.md", directoryRule+"# Scope\n", 0o644)
	return root, source
}

func TestCleanProducerDirectoryReferences(t *testing.T) {
	binary := journeyBuiltBinary(t)
	for _, selected := range []string{".", "packages/orbit"} {
		t.Run(selected, func(t *testing.T) {
			root, source := directoryProducer(t, selected)
			const target = "example/renamed"
			const checkoutRule = "---\nalwaysApply: false\napplyTo: \"skills/alpha/**, skills/tessl-helper/**, docs/**/guide?.md, docs/release!/*.md, *.go, samples/? — when checking the sample\"\n---\n"
			reverify2Put(t, source, "rules/scope.md", checkoutRule+"# Scope\n", 0o644)
			const config = "{\r\n  \"include\" : [\"skills/alpha/bin\", \"skills/alphabet/**\", \"skills/tessl-helper/**\",\r\n" +
				`    "./.tessl/plugins/legacy/orbit/skills/alpha/", "\u002etessl\/plugins/legacy/orbit/skills\/alpha/bin/\u002a\u002a/*.py",` + "\r\n" +
				`    "https://example.org/.tessl*/plugins/foreign/orbit/**"],` +
				"\r\n  \"pythonVersion\" : \"3.12\", \"comment\": \"https://example.org/" + directoryMount + "\"\r\n}\r\n"
			wantConfig := strings.Replace(config, "./"+directoryMount+"/", "./", 1)
			wantConfig = strings.Replace(wantConfig, `\u002etessl\/plugins/legacy/orbit/`, "", 1)
			const fixture = "skills/alphabet/tests/test_mount.py"
			const fixtureBody = "# Literal fixture operands\r\n" +
				`note = "Previously described\x20the sample directory"` + "\r\n" +
				`label = '\N{LATIN SMALL LETTER A}'` + "\r\n" +
				`example = '\\x2etessl/plugins/foreign/orbit'` + "\r\n" +
				`root = "` + directoryMount + "/skills/alpha\"\r\n" +
				"bin='" + directoryMount + "/skills/alpha/bin/'  # Keep the quote and comment\r\n" +
				`script = "` + directoryMount + "/skills/alpha/bin/run.py\"\r\n" +
				`provenance = "https://example.org/.tessl/plugins/foreign/orbit/skills/alpha"` + "\r\n" +
				`multiline = """` + "\r\n" +
				`example = '\x2etessl/plugins/foreign/orbit'` + "\r\n" +
				`"""` + "\r\n"
			reverify2Put(t, source, "pyrightconfig.json", config, 0o640)
			reverify2Put(t, source, fixture, fixtureBody, 0o755)
			project := newJourneyProject(t, nil)
			args := acceptanceCleanArgs(source, "https://github.com/"+target)
			before := snapshotProjectTree(t, root)
			dry := journeyResult(t, project.runBinary(binary, 0, append(slices.Clone(args), "--dry-run")...).stdout)
			assertTreeUnchanged(t, before, root, "directory dry-run")
			applied := journeyResult(t, project.runBinary(binary, 0, args...).stdout)
			if dry["wrote"] != false || applied["wrote"] != true || !reflect.DeepEqual(dry["changes"], applied["changes"]) {
				t.Fatal("directory preview and apply report different changes")
			}
			for _, change := range applied["changes"].([]any) {
				fields := change.(map[string]any)
				if fields["operation"] != "remove" {
					name := fields["path"].(string)
					assertFileBody(t, root, name, fields["after"].(string))
					assertCleanMode(t, root, name, os.FileMode(fields["afterMode"].(float64)))
				}
			}
			assertFileBody(t, source, "pyrightconfig.json", wantConfig)
			assertCleanMode(t, source, "pyrightconfig.json", 0o640)
			canonical := path.Join(selected, "skills/alpha")
			wantFixture := strings.NewReplacer(
				directoryMount+"/skills/alpha\"", canonical+"/\"",
				directoryMount+"/skills/alpha/", canonical+"/",
			).Replace(fixtureBody)
			assertFileBody(t, source, fixture, wantFixture)
			assertCleanMode(t, source, fixture, 0o755)
			assertFileBody(t, source, "rules/scope.md", checkoutRule+
				"Apply this rule only under the following condition.\n\nwhen checking the sample\n\n# Scope\n")
			m, err := manifest.Load(root)
			if err != nil {
				t.Fatal(err)
			}
			rule := m.Artifacts.Rules[0]
			if rule.Path != path.Join(selected, "rules/scope.md") || rule.Activation.Mode != manifest.ActivationPaths ||
				!slices.Equal(rule.Activation.Paths, []string{"skills/alpha/**", "skills/tessl-helper/**", "docs/**/guide?.md", "docs/release!/*.md", "*.go", "samples/?"}) {
				t.Fatalf("rule activation changed: %+v", rule)
			}
			settled := snapshotProjectTree(t, root)
			replay := journeyResult(t, project.runBinary(binary, 0, args...).stdout)
			if replay["current"] != true || replay["wrote"] != false {
				t.Fatalf("directory receipt replay not inert: %+v", replay)
			}
			assertTreeUnchanged(t, settled, root, "directory receipt replay")

			// Use the shipped adapters without requiring a network or Python.
			consumer := newJourneyProject(t, nil)
			consumer.runBinary(binary, 0, "install", "file:"+root, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
			consumer.runBinary(binary, 0, "realize")
			for _, agent := range []string{".codex", ".claude", ".cursor"} {
				alpha := nativeSkillDirectory(agent, target, "alpha")
				alphabet := nativeSkillDirectory(agent, target, "alphabet")
				assertProjectFile(t, consumer, alphabet+"/tests/test_mount.py", strings.ReplaceAll(wantFixture, canonical+"/", alpha+"/"), 0o755)
				assertProjectFile(t, consumer, alpha+"/bin/run.py", "print('orbital test')\n", 0o755)
			}
			assertTreeUnchanged(t, settled, root, "local install and realization")
		})
	}
}

func TestCleanProducerDirectoryReferenceRefusals(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const config = "pyrightconfig.json"
	const fixture = "skills/alpha/tests/test_mount.py"
	const rule = "rules/scope.md"
	for _, tc := range []struct {
		name, file, body, reason string
		line                     int
	}{
		{"foreign-identity", config, `{"include":[".tessl/plugins/example/renamed/skills/alpha"]}`, "exact installation path", 1},
		{"foreign-include-mount-wildcard", config, `{"include":[".tessl*/plugins/foreign/orbit/**"]}`, "include glob may select a mount", 1},
		{"foreign-include-absolute-wildcard", config, `{"include":["/tmp/example/.tessl*/plugins/foreign/orbit/**"]}`, "include glob may select a mount", 1},
		{"owned-include-absolute-store-wildcard", config, `{"include":["/.tessl/pl?gins/legacy/orbit/skills/alpha/**"]}`, "include glob may select a mount", 1},
		{"foreign-include-windows-wildcard", config, `{"include":["C:\\sample\\.TESSL*\\Plugins\\foreign\\orbit\\**"]}`, "include glob may select a mount", 1},
		{"foreign-include-normalized-wildcard", config, `{"include":[".tessl*//./sample/../pl?gins/foreign/orbit/**"]}`, "include glob may select a mount", 1},
		{"foreign-include-store-wildcard", config, `{"include":[".te?sl/**/pl?gins/foreign/orbit/**"]}`, "include glob may select a mount", 1},
		{"owned-include-mount-wildcard", config, `{"include":[".tessl*/plugins/legacy/orbit/skills/alpha/**"]}`, "include glob may select a mount", 1},
		{"foreign-include-with-spaces", config, `{"include":["/tmp/example checkout/\u002etessl/plugins/foreign/orbit/skills/alpha"]}`, "not a static directory", 1},
		{"foreign-include-repeated-separator", config, `{"include":[".tessl//plugins/foreign/orbit/skills/alpha"]}`, "not a static directory", 1},
		{"foreign-include-parent-step", config, `{"include":[".tessl/sample/../plugins/foreign/orbit/skills/alpha"]}`, "not a static directory", 1},
		{"foreign-include-windows", config, `{"include":["C:\\example checkout\\.tessl\\plugins\\foreign\\orbit\\skills\\alpha"]}`, "not a static directory", 1},
		{"owned-include-dot-step", config, `{"include":[".tessl/./plugins/legacy/orbit/skills/alpha"]}`, "not a static directory", 1},
		{"foreign-fixture-with-spaces", fixture, `mount = '/tmp/example checkout/.tessl/plugins/foreign/orbit/skills/alpha'`, "exact installation path", 1},
		{"foreign-fixture-hex-escape", fixture, `mount = '\x2etessl/plugins/foreign/orbit'`, "escaped Tessl fixture mount", 1},
		{"foreign-fixture-after-unsupported-escape", fixture, "note = '\\N{LATIN SMALL LETTER A}'\r\n# comment\r\n" + `mount = '\x2etessl/plugins/foreign/orbit'`, "escaped Tessl fixture mount", 3},
		{"foreign-fixture-unicode-and-octal-escapes", fixture, `mount = "\u002etessl\057plu\U00000067ins/foreign/orbit"`, "escaped Tessl fixture mount", 1},
		{"owned-fixture-escaped-directory", fixture, `mount = '\x2etessl/plugins/legacy/orbit/skills/alpha'`, "escaped Tessl fixture mount", 1},
		{"owned-fixture-escaped-file", fixture, `mount = '\x2etessl/plugins/legacy/orbit/skills/alpha/bin/run.py'`, "escaped Tessl fixture mount", 1},
		{"foreign-fixture-relative-with-spaces", fixture, `mount = 'example checkout /.tessl/plugins/foreign/orbit/skills/alpha'`, "exact installation path", 1},
		{"ambiguous-fixture-text", fixture, `note = 'Previously described /.tessl/plugins/foreign/orbit/skills/alpha'`, "exact installation path", 1},
		{"owned-fixture-repeated-separator", fixture, `mount = '` + directoryMount + `//skills/alpha'`, "not a supported static path", 1},
		{"identity-prefix", fixture, `mount = ".tessl/plugins/legacy/orbital/skills/alpha"`, "exact installation path", 1},
		{"directory-prefix", fixture, `mount = "` + directoryMount + `/skills/alphabets"`, "single skill directory", 1},
		{"aggregate", config, `{"include":["` + directoryMount + `/skills/**"]}`, "aggregates a declared skill", 1},
		{"overlapping-skills", fixture, `mount = "` + directoryMount + `/skills/alpha/bin"`, "more than one declared skill owner", 1},
		{"package-root", fixture, `mount = "` + directoryMount + `"`, "no single skill destination", 1},
		{"empty", config, `{"include":["` + directoryMount + `/skills/alpha/empty"]}`, "published content", 1},
		{"not-a-directory", config, `{"include":["` + directoryMount + `/skills/alpha/bin/run.py"]}`, "single skill directory", 1},
		{"traversal", config, `{"include":["` + directoryMount + `/skills/alpha/bin/../**"]}`, "supported glob suffix", 1},
		{"dynamic-config", config, `{"include":["` + directoryMount + `/skills/alpha/${SECRET_SAMPLE}"]}`, "static directory", 1},
		{"unsupported-field", config, "{\n  \"exclude\":[\"" + directoryMount + "/skills/alpha/bin/run.py\"]\n}", "owned reference", 2},
		{"escaped-unsupported-field", config, "{\n  \"exclude\":[\"" + `\u002etessl/plugins/legacy/orbit/skills/alpha/bin` + "\"]\n}", "outside a supported", 2},
		{"duplicate-include", config, "{\n  \"include\":[],\n  \"include\":[\"" + `\u002etessl/plugins/legacy/orbit/skills/alpha` + "\"]\n}", "ambiguous", 3},
		{"duplicate-wildcard-include", config, "{\n  \"include\":[],\n  \"include\":[\"/tmp/example/.tessl*/plugins/foreign/orbit/**\"]\n}", "ambiguous", 3},
		{"interpolation", fixture, `mount = f"` + directoryMount + `/skills/alpha/{SECRET_SAMPLE}"`, "not a complete supported quoted assignment", 1},
		{"concatenation", fixture, `mount = "` + directoryMount + `/skills/alpha" + "/bin"`, "not a complete supported quoted assignment", 1},
		{"foreign-computed", fixture, `mount = (".tessl/plugins/foreign/orbit" "/skills/alpha")`, "not a complete supported quoted assignment", 1},
		{"foreign-call", fixture, `mount = Path(".tessl/plugins/foreign/orbit/skills/alpha")`, "not a complete supported quoted assignment", 1},
		{"quoted-content", fixture, "text = \"\"\"\nmount = '" + directoryMount + "/skills/alpha'\n\"\"\"", "owned reference", 2},
		{"native-boundary", fixture, `mount ="` + directoryMount + `/skills/alpha"`, "native rebasing boundary", 1},
		{"native-comment-boundary", fixture, "# An unmatched \"\nmount = \"" + directoryMount + "/skills/alpha\"", "native rebasing boundary", 2},
		{"activation", rule, "---\nalwaysApply: false\napplyTo: \"" + directoryMount + "/skills/alpha/** — only here\"\n---\n# Scope\n", "may select Tessl state", 3},
		{"activation-mount-wildcard", rule, "---\nalwaysApply: false\napplyTo: \".tessl*/plugins/foreign/orbit/skills/alpha/** — when editing the helper\"\n---\n# Scope\n", "may select Tessl state", 3},
		{"activation-root-globstar", rule, "---\nalwaysApply: false\napplyTo: \"**/*.py — only here\"\n---\n# Scope\n", "may select Tessl state", 3},
		{"activation-unsupported-syntax", rule, "---\nalwaysApply: false\nglobs: \"[.]tessl/plugins/** — only here\"\n---\n# Scope\n", "uses unsupported glob syntax", 3},
		{"activation-mixed-checkout-and-installed-file", rule, "---\nalwaysApply: false\n# Keep this line in the field location.\npaths: \"skills/alpha/**, " + directoryMount + "/skills/alpha/bin/run.py — when editing the helper\"\n---\n# Scope\n", "may select Tessl state", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			root, source := directoryProducer(t, "packages/orbit")
			if tc.name == "overlapping-skills" {
				reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["skills/alpha","skills/alpha/bin"],"rules":["rules/scope.md"]}`, 0o644)
				reverify2Put(t, source, "skills/alpha/bin/SKILL.md", "---\nname: bin\ndescription: Overlapping synthetic skill.\n---\n# Example\n", 0o644)
			}
			if err := os.Mkdir(filepath.Join(source, "skills/alpha/empty"), 0o755); err != nil {
				t.Fatal(err)
			}
			reverify2Put(t, source, tc.file, tc.body+"\n", 0o644)
			args := acceptanceCleanArgs(source, "https://github.com/example/renamed")
			before := snapshotProjectTree(t, root)
			for _, flags := range [][]string{{"--dry-run"}, nil} {
				run := project.runBinary(binary, 1, append(slices.Clone(args), flags...)...)
				var refusal struct{ Result producerconvert.Report }
				if err := json.Unmarshal([]byte(run.stderr), &refusal); err != nil {
					t.Fatal(err)
				}
				blockers := refusal.Result.Blockers
				if refusal.Result.Wrote || len(blockers) != 1 || blockers[0].Path != path.Join("packages/orbit", tc.file) ||
					!slices.Equal(blockers[0].Lines, []int{tc.line}) || !strings.Contains(blockers[0].Reason, tc.reason) ||
					strings.Contains(run.stderr, "SECRET_SAMPLE") {
					t.Fatalf("unexpected refusal: %s", run.stderr)
				}
				if tc.file == rule {
					const remedy = "--conversion-input cannot edit rule activation frontmatter. " +
						"If the rule author intends to match paths in the consumer checkout, revise this field in the source frontmatter to use supported checkout globs and rerun with --dry-run. " +
						"Otherwise, leave the source unchanged. This activation cannot be migrated automatically."
					if len(blockers[0].InputFields) != 0 || blockers[0].Remedy != remedy ||
						strings.Contains(blockers[0].Reason, "reviewed policy conversion") {
						t.Fatalf("unexpected activation diagnostic: %+v", blockers[0])
					}
				}
				assertTreeUnchanged(t, before, root, "unsupported directory operand")
			}
		})
	}
}
