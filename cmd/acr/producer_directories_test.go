package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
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
			const checkoutOnly = "skills/alphabet/checkout-only.txt"
			const foreign = ".tessl/plugins/legacy/orbital/skills/alpha/marker.txt"
			reverify2Put(t, root, foreign, "foreign checkout content\n", 0o640)
			if selected != "." {
				// A nearby checkout-only directory does not compete with skills/alpha.
				reverify2Put(t, root, checkoutOnly, "not package content\n", 0o644)
			}
			const target = "example/renamed"
			checkoutRule := "---\nalwaysApply: false\npaths: \"skills/alpha/**, samples/? — when checking the sample\"\n---\n"
			wantActivation := []string{"skills/alpha/**", "samples/?"}
			if selected == "." {
				wantActivation = []string{"skills/alpha/**", "skills/tessl-helper/**", "docs/**/guide?.md", "docs/release!/*.md", "*.go", "samples/?"}
				checkoutRule = "---\nalwaysApply: false\napplyTo: \"" + strings.Join(wantActivation, ", ") +
					" — when checking the sample\"\n---\n"
			}
			const ruleBody = "# Scope\n\nUse \x60" + directoryMount + "/skills/alpha/bin\x60.\n"
			reverify2Put(t, source, "rules/scope.md", checkoutRule+ruleBody, 0o644)
			const spacedDirectory = "skills/alpha/bin tools"
			reverify2Put(t, source, spacedDirectory+"/run.py", "print('spaced directory fixture')\n", 0o644)
			const spacedSelector = `"./` + directoryMount + `/` + spacedDirectory + `"`
			const spacedGlobSelector = `"./` + directoryMount + `/` + spacedDirectory + `/**/*.py"`
			const config = "{\r\n  \"include\" : [\"skills/alpha/bin\", \"skills/alphabet/**\", \"skills/tessl-helper/**\",\r\n" +
				`    "./.tessl/plugins/legacy/orbit/skills/alpha/", "\u002etessl\/plugins/legacy/orbit/skills\/alpha/bin/\u002a\u002a/*.py",` + "\r\n" +
				"    " + spacedSelector + ", " + spacedGlobSelector + ",\r\n" +
				`    "https://example.org/.tessl*/plugins/foreign/orbit/**"],` +
				"\r\n  \"exclude\" : [\"./" + directoryMount + "/skills/alpha/bin/**/gen?.py\"],\r\n" +
				"  \"ignore\": [\"\\u002etessl\\/plugins/legacy\\/orbit/skills\\/alpha/bin/**/gen\\u003f.py\"],\r\n" +
				"  \"str\\u0069ct\": [\"\\u002e\\/.tessl/plugins/legacy/orbit\\/skills/alpha/bin\\u0020tools/\\u002a\\u002a/*.py\"],\r\n" +
				"  \"pythonVersion\" : \"3.12\", \"comment\": \"https://example.org/" + directoryMount + "\"\r\n}\r\n"
			wantConfig := strings.Replace(config, spacedSelector, `"./`+spacedDirectory+`"`, 1)
			wantConfig = strings.Replace(wantConfig, spacedGlobSelector, `"./`+spacedDirectory+`/**/*.py"`, 1)
			wantConfig = strings.Replace(wantConfig, "./"+directoryMount+"/", "./", 1)
			wantConfig = strings.Replace(wantConfig, `\u002etessl\/plugins/legacy/orbit/`, "", 1)
			wantConfig = strings.Replace(wantConfig, "./"+directoryMount+"/", "./", 1)
			wantConfig = strings.Replace(wantConfig, "\\u002etessl\\/plugins/legacy\\/orbit/", "", 1)
			wantConfig = strings.Replace(wantConfig, ".tessl/plugins/legacy/orbit\\/", "", 1)
			const markdown = "skills/alphabet/references/paths.md"
			const backtickFile = "/bin/data\x60name.txt"
			reverify2Put(t, source, "skills/alpha"+backtickFile, "example data\n", 0o644)
			const markdownBody = "# Cross-skill references\r\n\r\n" +
				"Exact file first: [runner](" + directoryMount + "/skills/alpha/bin/run.py#entry).\r\n" +
				"Prefixed exact file: [runner](./" + directoryMount + "/skills/alpha/bin/run.py#entry \"Keep this title\").\r\n" +
				"Tight angle file: [runner](<./" + directoryMount + "/skills/alpha/bin/run.py>).\r\n" +
				"Tight angle with fragment: [runner](<" + directoryMount + "/skills/alpha/bin/run.py#entry> \"Keep this title\").\r\n" +
				"Literal backtick: [*data*](" + directoryMount + "/skills/alpha" + backtickFile + "#entry \"Keep this title\")—\x60\x60" + directoryMount + "/skills/alpha" + backtickFile + "\x60\x60.\r\n" +
				"Malformed URL: https://bad^host/(name\x60" + directoryMount + "/skills/alpha/bin/run.py\x60@example.test).\r\n" +
				"Opaque URL: https://good.example/(name\x60" + directoryMount + "/skills/alpha/bin/run.py\x60@example.test).\r\n" +
				"Supported angle boundary: [runner]( <./" + directoryMount + "/skills/alpha/bin/run.py#entry> \"Keep this title\").\r\n" +
				"Prefixed code file: \x60\x60 ./" + directoryMount + "/skills/alpha/bin/run.py \x60\x60.\r\n" +
				"Subdirectory: \x60\x60 " + directoryMount + "/skills/alpha/bin \x60\x60.\r\n" +
				"Skill root: \x60" + directoryMount + "/skills/alpha\x60.\r\n" +
				"The \x60\x60 skills/alpha \x60\x60 directory owns the schema, not \x60alphabet\x60.\r\n" +
				"Foreign file: \x60.tessl/plugins/foreign/orbit/skills/alpha/bin/run.py\x60.\r\n" +
				"Prefixed foreign file: [runner](./.tessl/plugins/legacy/orbital/skills/alpha/bin/run.py#entry).\r\n" +
				"Foreign angle: [runner](<./.tessl/plugins/legacy/orbital/skills/alpha/bin/run.py>).\r\n" +
				"[Directory](./" + directoryMount + "/skills/alpha/ \"Retain this title\").\r\n"
			reverify2Put(t, source, markdown, markdownBody, 0o644)
			const schema = "skills/alpha/state-schema.md"
			const schemaTail = "\x60 owns the artifact shape. Shape changes originate here.\r\n"
			reverify2Put(t, source, schema, "\x60"+path.Join(selected, "skills/alpha")+schemaTail, 0o644)
			const readme = "# Checkout documentation\r\n\r\n" +
				"[Scope](./rules/scope.md) and [plain scope](rules/scope.md).\r\n" +
				"[Scope details](<./rules/scope.md#scope> \"Keep this title\").\r\n"
			reverify2Put(t, source, "README.md", readme, 0o640)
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
			dry := project.runBinary(binary, 0, append(slices.Clone(args), "--dry-run")...).stdout
			assertTreeUnchanged(t, before, root, "directory dry-run")
			applied := project.runBinary(binary, 0, args...).stdout
			report := func(stream string) (wrote bool, changes json.RawMessage, published []string) {
				var envelope struct {
					Result struct {
						Wrote          bool
						Changes        json.RawMessage
						PublishedFiles []string
					}
				}
				if err := json.Unmarshal([]byte(stream), &envelope); err != nil {
					t.Fatal(err)
				}
				return envelope.Result.Wrote, envelope.Result.Changes, envelope.Result.PublishedFiles
			}
			dryWrote, dryChanges, dryPublished := report(dry)
			appliedWrote, appliedChanges, appliedPublished := report(applied)
			if dryWrote || !appliedWrote || !bytes.Equal(dryChanges, appliedChanges) {
				t.Fatal("directory preview and apply report different changes")
			}
			wantPublished := []string{manifest.Filename}
			for _, name := range []string{
				"rules/scope.md", "skills/alpha/SKILL.md", "skills/alpha" + backtickFile,
				"skills/alpha/bin/run.py", spacedDirectory + "/run.py", schema, "skills/alphabet/SKILL.md", markdown,
				fixture, "skills/tessl-helper/SKILL.md",
			} {
				wantPublished = append(wantPublished, path.Join(selected, name))
			}
			slices.Sort(wantPublished)
			if !slices.Equal(dryPublished, wantPublished) || !slices.Equal(appliedPublished, wantPublished) {
				t.Fatalf("publication inventory differs from %v: preview=%v apply=%v", wantPublished, dryPublished, appliedPublished)
			}
			result := journeyResult(t, applied)
			for _, change := range result["changes"].([]any) {
				fields := change.(map[string]any)
				if fields["path"] == path.Join(selected, "README.md") {
					t.Fatalf("checkout README was scheduled for an edit: %+v", fields)
				}
				if fields["operation"] != "remove" {
					name := fields["path"].(string)
					assertFileBody(t, root, name, fields["after"].(string))
					assertCleanMode(t, root, name, os.FileMode(fields["afterMode"].(float64)))
				}
			}
			if selected != "." {
				assertFileBody(t, root, checkoutOnly, "not package content\n")
			}
			assertFileBody(t, root, foreign, "foreign checkout content\n")
			assertCleanMode(t, root, foreign, 0o640)
			assertFileBody(t, source, "README.md", readme)
			assertCleanMode(t, source, "README.md", 0o640)
			assertFileBody(t, source, "pyrightconfig.json", wantConfig)
			assertCleanMode(t, source, "pyrightconfig.json", 0o640)
			canonical := path.Join(selected, "skills/alpha")
			wantFixture := strings.NewReplacer(
				directoryMount+"/skills/alpha\"", canonical+"/\"",
				directoryMount+"/skills/alpha/", canonical+"/",
			).Replace(fixtureBody)
			assertFileBody(t, source, fixture, wantFixture)
			assertCleanMode(t, source, fixture, 0o755)
			wantMarkdown := strings.NewReplacer(
				"\x60\x60 skills/alpha \x60\x60", "\x60\x60 "+canonical+"/ \x60\x60",
				"./"+directoryMount+"/skills/alpha/", canonical+"/",
				directoryMount+"/skills/alpha\x60", canonical+"/\x60",
				directoryMount+"/skills/alpha", canonical,
			).Replace(markdownBody)
			const opaqueURL = "https://good.example/(name\x60"
			wantMarkdown = strings.Replace(wantMarkdown, opaqueURL+canonical, opaqueURL+directoryMount+"/skills/alpha", 1)
			assertFileBody(t, source, markdown, wantMarkdown)
			assertFileBody(t, source, schema, "\x60"+canonical+"/"+schemaTail)
			assertFileBody(t, source, "rules/scope.md", checkoutRule+
				"Apply this rule only under the following condition.\n\nwhen checking the sample\n\n"+
				strings.ReplaceAll(ruleBody, directoryMount+"/skills/alpha", canonical))
			m, err := manifest.Load(root)
			if err != nil {
				t.Fatal(err)
			}
			rule := m.Artifacts.Rules[0]
			if rule.Path != path.Join(selected, "rules/scope.md") || rule.Activation.Mode != manifest.ActivationPaths ||
				!slices.Equal(rule.Activation.Paths, wantActivation) {
				t.Fatalf("rule activation changed: %+v", rule)
			}
			settled := snapshotProjectTree(t, root)
			validation := project.runBinary(binary, 0, "validate", root, "--json")
			var validated struct {
				Result struct {
					Valid bool
					Files []string
				}
			}
			if err := json.Unmarshal([]byte(validation.stdout), &validated); err != nil {
				t.Fatal(err)
			}
			if !validated.Result.Valid || !slices.Equal(validated.Result.Files, wantPublished) {
				t.Fatalf("final validation differs from publication inventory %v: %s", wantPublished, validation.stdout)
			}
			assertTreeUnchanged(t, settled, root, "final validation")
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
				wantNativeMarkdown := "# Cross-skill references\r\n\r\n" +
					"Exact file first: [runner](" + alpha + "/bin/run.py#entry).\r\n" +
					"Prefixed exact file: [runner](" + alpha + "/bin/run.py#entry \"Keep this title\").\r\n" +
					"Tight angle file: [runner](<" + alpha + "/bin/run.py>).\r\n" +
					"Tight angle with fragment: [runner](<" + alpha + "/bin/run.py#entry> \"Keep this title\").\r\n" +
					"Literal backtick: [*data*](" + alpha + backtickFile + "#entry \"Keep this title\")—\x60\x60" + alpha + backtickFile + "\x60\x60.\r\n" +
					"Malformed URL: https://bad^host/(name\x60" + alpha + "/bin/run.py\x60@example.test).\r\n" +
					"Opaque URL: " + opaqueURL + directoryMount + "/skills/alpha/bin/run.py\x60@example.test).\r\n" +
					"Supported angle boundary: [runner]( <" + alpha + "/bin/run.py#entry> \"Keep this title\").\r\n" +
					"Prefixed code file: \x60\x60 " + alpha + "/bin/run.py \x60\x60.\r\n" +
					"Subdirectory: \x60\x60 " + alpha + "/bin \x60\x60.\r\n" +
					"Skill root: \x60" + alpha + "/\x60.\r\n" +
					"The \x60\x60 " + alpha + "/ \x60\x60 directory owns the schema, not \x60alphabet\x60.\r\n" +
					"Foreign file: \x60.tessl/plugins/foreign/orbit/skills/alpha/bin/run.py\x60.\r\n" +
					"Prefixed foreign file: [runner](./.tessl/plugins/legacy/orbital/skills/alpha/bin/run.py#entry).\r\n" +
					"Foreign angle: [runner](<./.tessl/plugins/legacy/orbital/skills/alpha/bin/run.py>).\r\n" +
					"[Directory](" + alpha + "/ \"Retain this title\").\r\n"
				assertProjectFile(t, consumer, alphabet+"/references/paths.md", wantNativeMarkdown, 0o644)
				assertProjectFile(t, consumer, alpha+"/state-schema.md", "\x60"+alpha+"/"+schemaTail, 0o644)
				assertProjectFile(t, consumer, alpha+"/SKILL.md", "---\nname: alpha\ndescription: Synthetic directory fixture.\n---\n# Example\n", 0o644)
				assertProjectFile(t, consumer, alpha+"/bin/run.py", "print('orbital test')\n", 0o755)
				assertProjectFile(t, consumer, alpha+backtickFile, "example data\n", 0o644)
			}
			assertTreeUnchanged(t, settled, root, "local install and realization")
		})
	}
}

func TestCleanProducerDirectoryReferenceRefusals(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const config = "pyrightconfig.json"
	const fixture = "skills/alpha/tests/test_mount.py"
	const markdown = "skills/alphabet/references/paths.md"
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
		{"missing-include-with-space", config, `{"include":["./` + directoryMount + `/skills/alpha/bin missing"]}`, "published content", 1},
		{"missing-include-recursive-glob-with-space", config, `{"include":["./` + directoryMount + `/skills/alpha/bin missing/**/*.py"]}`, "published content", 1},
		{"nonrecursive-include-glob-with-space", config, `{"include":["./` + directoryMount + `/skills/alpha/bin tools/*.py"]}`, "supported glob suffix", 1},
		{"include-space-in-glob-suffix", config, `{"include":["./` + directoryMount + `/skills/alpha/bin tools/**/gen files/*.py"]}`, "supported glob suffix", 1},
		{"not-a-directory", config, `{"include":["` + directoryMount + `/skills/alpha/bin/run.py"]}`, "single skill directory", 1},
		{"traversal", config, `{"include":["` + directoryMount + `/skills/alpha/bin/../**"]}`, "supported glob suffix", 1},
		{"dynamic-config", config, `{"include":["` + directoryMount + `/skills/alpha/${SECRET_SAMPLE}"]}`, "static directory", 1},
		{"exclude-exact-file", config, "{\n  \"exclude\":[\"" + directoryMount + "/skills/alpha/bin/run.py\"]\n}", "single skill directory", 2},
		{"unsupported-field", config, "{\n  \"stubPath\":\"" + directoryMount + "/skills/alpha/bin\"\n}", "owned reference", 2},
		{"escaped-unsupported-field", config, "{\n  \"stubPath\":\"\\u002etessl/plugins/legacy/orbit/skills/alpha/bin\"\n}", "outside a supported", 2},
		{"nested-selector", config, "{\n  \"executionEnvironments\":[{\"ignore\":[\"\\u002etessl/plugins/legacy/orbit/skills/alpha/bin\"]}]\n}", "outside a supported", 2},
		{"non-array-selector", config, "{\n  \"strict\":\"\\u002etessl/plugins/legacy/orbit/skills/alpha/bin\"\n}", "outside a supported", 2},
		{"non-string-selector-element", config, "{\n  \"ignore\":[{\"include\":[\"\\u002etessl/plugins/legacy/orbit/skills/alpha/bin\"]}]\n}", "outside a supported", 2},
		{"duplicate-exclude", config, "{\n  \"exclude\":[],\n  \"excl\\u0075de\":[\"\\u002etessl/plugins/legacy/orbit/skills/alpha/bin\"]\n}", "ambiguous", 3},
		{"duplicate-include", config, "{\n  \"include\":[],\n  \"include\":[\"" + `\u002etessl/plugins/legacy/orbit/skills/alpha` + "\"]\n}", "ambiguous", 3},
		{"duplicate-wildcard-include", config, "{\n  \"include\":[],\n  \"include\":[\"/tmp/example/.tessl*/plugins/foreign/orbit/**\"]\n}", "ambiguous", 3},
		{"interpolation", fixture, `mount = f"` + directoryMount + `/skills/alpha/{SECRET_SAMPLE}"`, "not a complete supported quoted assignment", 1},
		{"concatenation", fixture, `mount = "` + directoryMount + `/skills/alpha" + "/bin"`, "not a complete supported quoted assignment", 1},
		{"foreign-computed", fixture, `mount = (".tessl/plugins/foreign/orbit" "/skills/alpha")`, "not a complete supported quoted assignment", 1},
		{"foreign-call", fixture, `mount = Path(".tessl/plugins/foreign/orbit/skills/alpha")`, "not a complete supported quoted assignment", 1},
		{"quoted-content", fixture, "text = \"\"\"\nmount = '" + directoryMount + "/skills/alpha'\n\"\"\"", "owned reference", 2},
		{"native-boundary", fixture, `mount ="` + directoryMount + `/skills/alpha"`, "native rebasing boundary", 1},
		{"native-comment-boundary", fixture, "# An unmatched \"\nmount = \"" + directoryMount + "/skills/alpha\"", "native rebasing boundary", 2},
		{"markdown-package-root", markdown, "# Paths\n\nUse \x60" + directoryMount + "\x60.", "no single skill destination", 3},
		{"markdown-aggregate", markdown, "Use \x60" + directoryMount + "/skills/**\x60.", "owned reference", 1},
		{"markdown-overlapping-skills", markdown, "Use \x60" + directoryMount + "/skills/alpha/bin\x60.", "more than one declared skill owner", 1},
		{"markdown-foreign", markdown, "[Directory](.tessl/plugins/foreign/orbit/skills/alpha/bin)", "exact installation path", 1},
		{"markdown-dynamic", markdown, "Use \x60" + directoryMount + "/skills/alpha/\x24{TARGET}\x60.", "owned reference", 1},
		{"markdown-command", markdown, "Try \x60ls " + directoryMount + "/skills/alpha/bin\x60.", "owned reference", 1},
		{"markdown-angle", markdown, "# Paths\n\n[Directory](<" + directoryMount + "/skills/alpha/> \"Keep this title\").", "not a supported static path", 3},
		{"markdown-shipped-rule-link", markdown, "# Paths\r\n\r\n[Scope](./rules/scope.md)", "require manual migration", 3},
		{"markdown-native-boundary", markdown, "Use\x60" + directoryMount + "/skills/alpha/bin\x60.", "native rebasing boundary", 1},
		{"descriptive-root-compound", markdown, "Use `ls skills/alpha`.", "owned reference", 1},
		{"descriptive-root-prose", markdown, "The skills/alpha directory owns the schema.", "owned reference", 1},
		{"descriptive-root-link", markdown, "[Owner](skills/alpha)", "owned reference", 1},
		{"descriptive-root-unterminated", markdown, "Use `skills/alpha for maintenance.", "owned reference", 1},
		{"descriptive-root-no-native-boundary", markdown, "Use`skills/alpha`.", "native rebasing boundary", 1},
		{"descriptive-root-missing-descendant", markdown, "Use `skills/alpha/missing`.", "owned reference", 1},
		{"descriptive-root-overlapping-skills", markdown, "`skills/alpha` owns the schema.", "aggregates a declared skill", 1},
		{"descriptive-root-ambiguous-checkout", markdown, "`packages/orbit/skills/alpha` owns the schema.", "more than one checkout destination", 1},
		{"descriptive-root-ambiguous-repository-root", markdown, "`skills/alpha` owns the schema.", "more than one checkout destination", 1},
		{"descriptive-root-symlink-parent", markdown, "`skills/alpha` owns the schema.", "cannot prove Markdown directory operand is unique", 1},
		{"descriptive-root-unpublished-entrypoint", markdown, "`skills/alpha` owns the schema.", "no published skill entrypoint", 1},
		{"descriptive-python-string", "skills/alphabet/tracker.py", "text = \"\"\"\n# skills/alpha — see its state-schema.md.\n\"\"\"", "owned reference", 2},
		{"markdown-prefixed-missing-destination", markdown, "# Paths\r\n\r\n[Directory](./" + directoryMount + "/skills/alpha/missing)", "require manual migration", 3},
		{"markdown-prefixed-missing-code", markdown, "# Paths\r\n\r\nUse \x60\x60 ./" + directoryMount + "/skills/alpha/missing \x60\x60.", "require manual migration", 3},
		{"activation", rule, "---\nalwaysApply: false\napplyTo: \"" + directoryMount + "/skills/alpha/** — only here\"\n---\n# Scope\n", "may select Tessl state", 3},
		{"activation-mount-wildcard", rule, "---\nalwaysApply: false\napplyTo: \".tessl*/plugins/foreign/orbit/skills/alpha/** — when editing the helper\"\n---\n# Scope\n", "may select Tessl state", 3},
		{"activation-root-globstar", rule, "---\nalwaysApply: false\napplyTo: \"**/*.py — only here\"\n---\n# Scope\n", "may select Tessl state", 3},
		{"activation-unsupported-syntax", rule, "---\nalwaysApply: false\nglobs: \"[.]tessl/plugins/** — only here\"\n---\n# Scope\n", "uses unsupported glob syntax", 3},
		{"activation-mixed-checkout-and-installed-file", rule, "---\nalwaysApply: false\n# Keep this line in the field location.\npaths: \"skills/alpha/**, " + directoryMount + "/skills/alpha/bin/run.py — when checking the sample\"\n---\n# Scope\n\nUse \x60" + directoryMount + "/skills/alpha/bin\x60.\n", "may select Tessl state", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			root, source := directoryProducer(t, "packages/orbit")
			if strings.HasSuffix(tc.name, "overlapping-skills") {
				reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["skills/alpha","skills/alpha/bin","skills/alphabet"],"rules":["rules/scope.md"]}`, 0o644)
				reverify2Put(t, source, "skills/alpha/bin/SKILL.md", "---\nname: bin\ndescription: Overlapping synthetic skill.\n---\n# Example\n", 0o644)
			}
			if tc.name == "descriptive-root-ambiguous-checkout" {
				reverify2Put(t, source, "packages/orbit/skills/alpha/state-schema.md", "# A second retained directory\n", 0o644)
			}
			if tc.name == "descriptive-root-ambiguous-repository-root" {
				// Even an empty checkout directory without a manifest competes.
				if err := os.MkdirAll(filepath.Join(root, "skills/alpha"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "descriptive-root-symlink-parent" {
				if err := os.Symlink(t.TempDir(), filepath.Join(root, "skills")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "descriptive-root-unpublished-entrypoint" {
				reverify2Put(t, root, ".gitignore", "/packages/orbit/skills/alpha/SKILL.md\n", 0o644)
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

func TestCleanProducerRechecksDescriptiveDirectoryBeforeApply(t *testing.T) {
	root, source := directoryProducer(t, "packages/orbit")
	reverify2Put(t, source, "skills/alpha/state-schema.md", "`skills/alpha` owns the schema.\n", 0o644)
	plan, err := producerconvert.Prepare(producerconvert.Options{
		PackageRoot: source,
		Repository:  "https://github.com/example/renamed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "skills/alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := snapshotProjectTree(t, root)
	report, err := plan.Apply()
	var refusal *producerconvert.Error
	if report.Wrote || !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != "skills/alpha" {
		t.Fatalf("late checkout competitor should refuse before writing: wrote %t, err %v", report.Wrote, err)
	}
	assertTreeUnchanged(t, before, root, "late checkout competitor")
}

func TestCleanProducerDirectoryExecutableMarkdownRuleParity(t *testing.T) {
	binary := journeyBuiltBinary(t)
	root, source := directoryProducer(t, ".")
	project := newJourneyProject(t, nil)
	const target = "example/renamed"
	const rule = "rules/scope.md"
	const frontmatter = "---\nalwaysApply: true\n---\n"
	const file = "skills/alpha/bin/run.py"
	args := acceptanceCleanArgs(source, "https://github.com/"+target)

	// Spaces inside the backticks gave the raw scanner a token boundary
	// even though the tilde attached to the opener blocks native rebasing.
	const descriptive = "The `skills/alpha` directory owns the schema.\n"
	reverify2Put(t, source, rule, frontmatter+"# Scope\nRead ~~` "+file+" `~~.\n"+descriptive, 0o755)
	chmodOrFail(t, filepath.Join(source, rule), 0o755)
	before := snapshotProjectTree(t, root)
	for _, flags := range [][]string{{"--dry-run"}, nil} {
		run := project.runBinary(binary, 1, append(slices.Clone(args), flags...)...)
		var refusal struct{ Result producerconvert.Report }
		if err := json.Unmarshal([]byte(run.stderr), &refusal); err != nil {
			t.Fatal(err)
		}
		blockers := refusal.Result.Blockers
		if refusal.Result.Wrote || len(blockers) != 1 || blockers[0].Path != rule ||
			!slices.Equal(blockers[0].Lines, []int{5}) || !strings.Contains(blockers[0].Reason, "native rebasing boundary") {
			t.Fatalf("executable rule did not refuse at its original operand: %s", run.stderr)
		}
		assertTreeUnchanged(t, before, root, "executable rule refusal")
	}

	// An em dash does introduce a native boundary. Convert an installed
	// path and check the actual rule bodies written by both renderer routes.
	const body = "# Scope\nRead—` " + directoryMount + "/" + file + " `.\n"
	reverify2Put(t, source, rule, frontmatter+body+descriptive, 0o755)
	project.runBinary(binary, 0, args...)
	assertFileBody(t, source, rule, frontmatter+strings.ReplaceAll(body, directoryMount+"/", "")+
		strings.Replace(descriptive, "skills/alpha", "skills/alpha/", 1))
	assertCleanMode(t, source, rule, 0o755)
	consumer := newJourneyProject(t, nil)
	consumer.runBinary(binary, 0, "install", "file:"+root, "--agent", "codex", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	consumer.runBinary(binary, 0, "realize")
	for _, rendered := range []struct{ file, agent string }{
		{"AGENTS.md", ".codex"},
		{".cursor/rules/" + nativeArtifactName(target, "scope") + ".mdc", ".cursor"},
	} {
		alpha := nativeSkillDirectory(rendered.agent, target, "alpha")
		want := "# Scope\nRead—` " + alpha + "/bin/run.py `.\n" + strings.Replace(descriptive, "skills/alpha", alpha+"/", 1)
		if got := readProjectText(t, consumer.root, rendered.file); !strings.Contains(got, want) {
			t.Errorf("%s must contain the rebased rule body %q, got %q", rendered.file, want, got)
		}
	}
}

func TestCleanProducerNestedRuleFallbackNativeContext(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const selected = "packages/orbit"
	const rule = "rules/scope.md"
	const target = "example/renamed"
	const local = "skills/alpha/bin/run.py"
	const canonical = selected + "/" + local
	const mounted = directoryMount + "/" + local
	const ordinary = "when the value begins with 'x'"
	const unmatched = "when the value begins with 'x"
	const boundary = "Markdown operand does not have a native rebasing boundary; review the operand and provide its intended checkout or native path"
	const folded = "Read prefix`cat\n@''`.\n"
	const linked = "Read [again]($MOVED#entry).\n"
	const mixed = "Read `$MOVED`.\n" +
		"Read prefix``cat\n\"\"@'' --file='$CANONICAL' $MOVED``.\n" + linked
	for _, lines := range []struct{ name, eol string }{{"lf", "\n"}, {"crlf", "\r\n"}} {
		for _, tc := range []struct {
			name, scope, body, operand string
			blockedLine                int
		}{
			{"no-prefix", "", folded, "./" + local, 0},
			{"ordinary-activation-mixed", ordinary, mixed, "./" + local, 0},
			{"unmatched-activation-without-partner", unmatched, "Read prefix`cat\n@\"\"`.\n", "./" + local, 0},
			{"activation-hides-fallback", unmatched, folded, "./" + local, 6},
			{"activation-hides-only-fallback", unmatched, folded + linked, "./" + local, 6},
			{"activation-hides-canonical", unmatched, folded, canonical, 6},
			{"activation-exposes-body-quoted-fallback", unmatched, "Read 'prefix`cat\n@`'.\n", "./" + local, 0},
			{"body-hides-fallback", "", "Read \"prefix``cat\n@``\".\n", local, 5},
			{"body-hides-dot-fallback", "", "Read 'prefix`cat\n@`'.\n", "./" + local, 5},
			{"body-hides-dot-fallback-with-empty-pair", "", "Read \"prefix``cat\n@''``\".\n", "./" + local, 5},
			{"attached-first-operand", ordinary, "Read prefix`@\ncat`.\n", "./" + local, 5},
		} {
			t.Run(lines.name+"/"+tc.name, func(t *testing.T) {
				eol := func(s string) string { return strings.ReplaceAll(s, "\n", lines.eol) }
				activation := func(prose string) (header, prefix string) {
					if prose == "" {
						return eol("---\nalwaysApply: true\n---\n"), ""
					}
					return eol("---\nalwaysApply: false\napplyTo: \"src/** — " + prose + "\"\n---\n"),
						eol("Apply this rule only under the following condition.\n\n" + prose + "\n\n")
				}
				body := func(operand, moved, stable string) string {
					return eol(strings.NewReplacer("@", operand, "$MOVED", moved, "$CANONICAL", stable).Replace(tc.body))
				}
				header, prefix := activation(tc.scope)
				original := header + body(tc.operand, mounted, canonical)
				want := header + prefix + body(canonical, canonical, canonical)
				root, source := directoryProducer(t, selected)
				reverify2Put(t, source, rule, original, 0o644)
				project := newJourneyProject(t, nil)
				args := acceptanceCleanArgs(source, "https://github.com/"+target)
				before := snapshotProjectTree(t, root)
				rulePath := path.Join(selected, rule)
				for _, dry := range []bool{true, false} {
					flags := slices.Clone(args)
					if dry {
						flags = append(flags, "--dry-run")
					}
					var envelope struct{ Result producerconvert.Report }
					if tc.blockedLine != 0 {
						run := project.runBinary(binary, 1, flags...)
						if err := json.Unmarshal([]byte(run.stderr), &envelope); err != nil {
							t.Fatal(err)
						}
						blockers := envelope.Result.Blockers
						if envelope.Result.Wrote || len(blockers) != 1 || blockers[0].Path != rulePath ||
							!slices.Equal(blockers[0].Lines, []int{tc.blockedLine}) || blockers[0].Reason != boundary {
							t.Fatalf("dry=%t: expected the boundary blocker at the original operand: %s", dry, run.stderr)
						}
						assertTreeUnchanged(t, before, root, "rule boundary refusal")
						continue
					}
					run := project.runBinary(binary, 0, flags...)
					if err := json.Unmarshal([]byte(run.stdout), &envelope); err != nil {
						t.Fatal(err)
					}
					report := envelope.Result
					i := slices.IndexFunc(report.Changes, func(change producerconvert.Change) bool { return change.Path == rulePath })
					if report.Wrote == dry || i < 0 || report.Changes[i].Before != original || report.Changes[i].After != want {
						t.Fatalf("dry=%t: expected byte-exact rule rewrite: %s", dry, run.stdout)
					}
					if dry {
						assertTreeUnchanged(t, before, root, "rule preview")
					}
				}
				if tc.blockedLine != 0 {
					// Stage the would-be conversion only after proving both
					// modes refused. The real adapters must leave the path
					// unresolved when given precisely those rule bytes.
					safeHeader, _ := activation(ordinary)
					reverify2Put(t, source, rule, safeHeader+eol("# Scope\n"), 0o644)
					project.runBinary(binary, 0, args...)
					reverify2Put(t, source, rule, want, 0o644)
				}
				assertFileBody(t, source, rule, want)
				consumer := newJourneyProject(t, nil)
				// The shared bundle adopts the destination file's line endings.
				writeProjectText(t, consumer.root, "AGENTS.md", eol("# Consumer\n"))
				consumer.runBinary(binary, 0, "install", "file:"+root, "--agent", "codex", "--agent", "cursor", "--freshness", "none", "--non-interactive")
				consumer.runBinary(binary, 0, "realize")
				for _, render := range []struct{ file, agent string }{
					{"AGENTS.md", ".codex"},
					{".cursor/rules/" + nativeArtifactName(target, "scope") + ".mdc", ".cursor"},
				} {
					destination := nativeSkillDirectory(render.agent, target, "alpha") + "/bin/run.py"
					operand := destination
					if tc.blockedLine != 0 {
						operand = canonical
					}
					wantNative := prefix + body(operand, destination, destination)
					if got := readProjectText(t, consumer.root, render.file); !strings.Contains(got, wantNative) {
						t.Errorf("%s must contain exact native rule body %q, got %q", render.file, wantNative, got)
					}
				}
			})
		}
	}
}

func TestCleanProducerDirectoryAndFileRequirePublishableSkillFiles(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const selected = "packages/orbit"
	const markdown = "skills/alphabet/references/paths.md"
	const support = "skills/alpha/cache/helper.txt"
	for _, tc := range []struct{ name, operand, target, reason string }{
		{"directory", directoryMount + "/skills/alpha/cache/", "skills/alpha/cache/", "published content"},
		{"prefixed-file", "./" + directoryMount + "/" + support, support, "require manual migration"},
		{"prefixed-file-fragment", "./" + directoryMount + "/" + support + "#entry", support + "#entry", "require manual migration"},
		{"file", directoryMount + "/" + support, support, "require manual migration"},
	} {
		for _, tracking := range []string{"ignored-untracked", "ignored-but-tracked"} {
			t.Run(tc.name+"/"+tracking, func(t *testing.T) {
				project := newJourneyProject(t, nil)
				root, source := directoryProducer(t, selected)
				reverify2Put(t, root, ".gitignore", "/packages/orbit/skills/alpha/cache/\n", 0o644)
				reverify2Put(t, source, support, "Synthetic support file.\n", 0o644)
				body := "# Paths\n\n[Cache](" + tc.operand + ")\n"
				want := "# Paths\n\n[Cache](" + selected + "/" + tc.target + ")\n"
				reverify2Put(t, source, markdown, body, 0o644)
				tracked := tracking == "ignored-but-tracked"
				if tracked {
					journeyGit(t, root, "add", "-f", "--", path.Join(selected, support))
				}
				args := acceptanceCleanArgs(source, "https://github.com/example/renamed")
				before := snapshotProjectTree(t, root)
				file := path.Join(selected, markdown)
				for _, flags := range [][]string{{"--dry-run"}, nil} {
					var result struct{ Result producerconvert.Report }
					if tracked {
						dryRun := len(flags) != 0
						run := project.runBinary(binary, 0, append(slices.Clone(args), flags...)...)
						if err := json.Unmarshal([]byte(run.stdout), &result); err != nil {
							t.Fatal(err)
						}
						i := slices.IndexFunc(result.Result.Changes, func(change producerconvert.Change) bool { return change.Path == file })
						if i < 0 || result.Result.Changes[i].Before != body || result.Result.Changes[i].After != want ||
							result.Result.Wrote == dryRun {
							t.Fatalf("expected the same Markdown rewrite in preview and apply: %s", run.stdout)
						}
						if dryRun {
							assertTreeUnchanged(t, before, root, "publishable operand dry-run")
						}
						continue
					}
					run := project.runBinary(binary, 1, append(slices.Clone(args), flags...)...)
					if err := json.Unmarshal([]byte(run.stderr), &result); err != nil {
						t.Fatal(err)
					}
					blockers := result.Result.Blockers
					if result.Result.Wrote || len(blockers) != 1 || blockers[0].Path != file ||
						!slices.Equal(blockers[0].Lines, []int{3}) || !strings.Contains(blockers[0].Reason, tc.reason) {
						t.Fatalf("unexpected refusal: %s", run.stderr)
					}
					assertTreeUnchanged(t, before, root, "ignored-only operand refusal")
				}
				if tracked {
					assertFileBody(t, source, markdown, want)
					validation := project.runBinary(binary, 0, "validate", root, "--json")
					if !strings.Contains(validation.stdout, `"packages/orbit/skills/alpha/cache/helper.txt"`) {
						t.Fatalf("tracked support file missing from validation inventory: %s", validation.stdout)
					}
				}
			})
		}
	}
}

func TestCleanProducerFileOwnershipPrecedesPublication(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const selected = "pkg"
	const checkoutTarget = "pkg/skills/a/run.py"
	const packageTarget = "pkg/pkg/skills/a/run.py"
	const markdown = "skills/a/paths.md"
	const reason = "owned reference has multiple declared file destinations; choose the intended path and migrate the file manually"
	for _, tc := range []struct{ name, ignored, visible string }{
		{"both-publishable", "", packageTarget + "\n" + checkoutTarget},
		{"checkout-target-ignored", checkoutTarget, packageTarget},
		{"package-target-ignored", packageTarget, checkoutTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			journeyGit(t, root, "init", "-q", "-b", "main")
			source := filepath.Join(root, selected)
			reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["skills/a","pkg/skills"]}`, 0o644)
			reverify2Put(t, source, "skills/a/SKILL.md", "---\nname: a\ndescription: First synthetic skill.\n---\n# First\n", 0o644)
			reverify2Put(t, source, "pkg/skills/SKILL.md", "---\nname: skills\ndescription: Second synthetic skill.\n---\n# Second\n", 0o644)
			reverify2Put(t, root, checkoutTarget, "print('checkout target')\n", 0o644)
			reverify2Put(t, root, packageTarget, "print('package target')\n", 0o644)
			reverify2Put(t, source, markdown, "# Paths\n\nUse `"+checkoutTarget+"`.\n", 0o644)
			if tc.ignored != "" {
				reverify2Put(t, root, ".gitignore", "/"+tc.ignored+"\n", 0o644)
			}
			visible := strings.Split(journeyGit(t, root, "ls-files", "--others", "--exclude-standard", "--", checkoutTarget, packageTarget), "\n")
			slices.Sort(visible)
			if got := strings.Join(visible, "\n"); got != tc.visible {
				t.Fatalf("fixture should expose %q to Git, got %q", tc.visible, got)
			}
			project := newJourneyProject(t, nil)
			args := acceptanceCleanArgs(source, "https://github.com/example/renamed")
			before := snapshotProjectTree(t, root)
			for _, flags := range [][]string{{"--dry-run"}, nil} {
				run := project.runBinary(binary, 1, append(slices.Clone(args), flags...)...)
				var refusal struct{ Result producerconvert.Report }
				if err := json.Unmarshal([]byte(run.stderr), &refusal); err != nil {
					t.Fatal(err)
				}
				blockers := refusal.Result.Blockers
				if refusal.Result.Wrote || len(blockers) != 1 || blockers[0].Path != path.Join(selected, markdown) ||
					!slices.Equal(blockers[0].Lines, []int{3}) || blockers[0].Reason != reason {
					t.Fatalf("expected an ambiguous reference refusal: %s", run.stderr)
				}
				assertTreeUnchanged(t, before, root, "ambiguous file ownership refusal")
			}
		})
	}
}
