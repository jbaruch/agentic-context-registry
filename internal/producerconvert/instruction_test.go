package producerconvert

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Executable examples a reader copies out of a skill instruction and runs. Each
// form reads the package version through the retired metadata directory joined
// separately from plugin.json, so a whole-file literal scan never sees the
// manifest path. The examples run for real before and after conversion.
type instructionForm struct {
	name    string
	body    string
	command func(t *testing.T, body string) []string
}

const instructionSplit = "Path('plugins/orbit') / '.tessl-plugin' / 'plugin.json'"

func fencedCommand(open, close string, interpreter ...string) func(*testing.T, string) []string {
	return func(t *testing.T, body string) []string {
		t.Helper()
		_, rest, found := strings.Cut(body, open)
		if !found {
			t.Fatalf("missing %q", open)
		}
		code, _, found := strings.Cut(rest, close)
		if !found {
			t.Fatalf("unterminated %q", close)
		}
		return append(append([]string{}, interpreter...), code)
	}
}

var instructionForms = []instructionForm{
	{
		name:    "fenced backticks python",
		body:    "# Check\nRun this Python example from the repository root to read the package version:\n\n```python\nimport json\nfrom pathlib import Path\np = " + instructionSplit + "\nprint(json.loads(p.read_text())['version'])\n```\n",
		command: fencedCommand("```python\n", "```", "python3", "-B", "-c"),
	},
	{
		name:    "fenced tildes shell",
		body:    "# Check\n\nFrom the repository root:\n\n~~~sh\npython3 -c \"import json;print(json.load(open('plugins/orbit/.tessl-plugin' '/plugin.json'))['version'])\"\n~~~~\n",
		command: fencedCommand("~~~sh\n", "~~~", "sh", "-c"),
	},
	{
		name: "indented python",
		body: "# Check\n\nRun from the repository root:\n\n    import json\n    from pathlib import Path\n    p = " + instructionSplit + "\n    print(json.loads(p.read_text())['version'])\n\nThat prints the version.\n",
		command: func(t *testing.T, body string) []string {
			var code []string
			for _, line := range strings.Split(body, "\n") {
				if strings.HasPrefix(line, "    ") {
					code = append(code, line[4:])
				}
			}
			return []string{"python3", "-B", "-c", strings.Join(code, "\n") + "\n"}
		},
	},
	{
		name:    "inline command",
		body:    "# Check\n\nRun `python3 -c \"import json;print(json.load(open('plugins/orbit/.tessl-plugin' + '/plugin.json'))['version'])\"` from the repository root.\n",
		command: fencedCommand("`", "`", "sh", "-c"),
	},
}

func runInstruction(t *testing.T, root string, argv []string) (string, error) {
	t.Helper()
	command := exec.Command(argv[0], argv[1:]...)
	command.Dir = root
	command.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	output, err := command.CombinedOutput()
	return string(output), err
}

func refusedInstruction(t *testing.T, root, name string, before tree, report Report, err error) {
	t.Helper()
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || refusal.Path != name || report.Wrote {
		t.Fatalf("executable instruction was not refused: %+v %v", report, err)
	}
	if !matches(before, treeAt(t, root)) {
		t.Fatal("refusal changed source")
	}
	absent(t, root, ReceiptPath)
	absent(t, root, transactionPath)
}

func TestExecutableInstructionFormsRefuseBeforeWrites(t *testing.T) {
	for _, form := range instructionForms {
		t.Run(form.name, func(t *testing.T) {
			root, opts := fixture(t)
			name := "plugins/orbit/skills/check/SKILL.md"
			put(t, root, name, form.body, 0o644)
			if output, err := runInstruction(t, root, form.command(t, form.body)); err != nil || output != "2.3.4\n" {
				t.Fatalf("original example: %q %v", output, err)
			}
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				refusedInstruction(t, root, name, before, report, err)
			}
			if output, err := runInstruction(t, root, form.command(t, read(t, root, name))); err != nil || output != "2.3.4\n" {
				t.Fatalf("example after refusal: %q %v", output, err)
			}
		})
	}
}

func TestExecutableInstructionBlockEdgesRefuseBeforeWrites(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"unclosed fence", "# Check\n\n```python\np = " + instructionSplit + "\n"},
		{"fence inside list item", "- Run it:\n\n  ```sh\n  cat plugins/orbit/'.tessl-plugin'/plugin.json\n  ```\n"},
		{"tab indented code", "# Check\n\n\tcat plugins/orbit/'.tessl-plugin'/plugin.json\n"},
		{"indented code after heading", "# Check\n    cat plugins/orbit/'.tessl-plugin'/plugin.json\n"},
		{"nested indented code in list item", "- Step one\n\n        cat plugins/orbit/'.tessl-plugin'/plugin.json\n"},
		{"double backtick inline command", "Run ``cat plugins/orbit/'.tessl-plugin'/plugin.json`` first.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			name := "plugins/orbit/skills/check/SKILL.md"
			put(t, root, name, tc.body, 0o644)
			before := treeAt(t, root)
			report, err := Convert(opts)
			refusedInstruction(t, root, name, before, report, err)
		})
	}
}

func TestLazyQuoteShellProofAcrossConversion(t *testing.T) {
	const marker = "'tessl label'"
	const direct = "printf '%s' " + marker
	for _, context := range []struct{ name, prefix, indent string }{
		{"document", "> Résumé\r\n<span>\r\n", ""},
		{"list item", "- > Résumé\r\n  <span>\r\n", "  "},
	} {
		t.Run(context.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, command string
				refuse        bool
			}{
				{"direct output", direct, false},
				{"captured", "value=$(" + direct + ")", true},
				{"redirected", direct + " >fixture-output", true},
				{"assigned", "MODE=" + marker + " printf '%s' fixture", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					root, opts := fixture(t)
					const name = "plugins/orbit/skills/check/SKILL.md"
					body := context.prefix + context.indent + "~~~sh\r\n" + context.indent + tc.command + "\r\n" + context.indent + "~~~"
					put(t, root, name, body, 0o644)
					before := treeAt(t, root)
					opts.DryRun = true
					preview, previewErr := Convert(opts)
					if preview.Wrote || !matches(before, treeAt(t, root)) {
						t.Fatal("preview changed source")
					}
					assertCorrection14NoResidue(t, root)
					opts.DryRun = false
					applied, applyErr := Convert(opts)
					if tc.refuse {
						refusedInstruction(t, root, name, before, preview, previewErr)
						refusedInstruction(t, root, name, before, applied, applyErr)
						want := []Blocker{{Path: name, Reason: "line 4: " + unresolvedShellContext}}
						if !reflect.DeepEqual(blockerReasons(preview.Blockers), want) || !reflect.DeepEqual(blockerReasons(applied.Blockers), want) {
							t.Fatalf("preview blockers %v, apply blockers %v; want %v", preview.Blockers, applied.Blockers, want)
						}
						return
					}
					if previewErr != nil || applyErr != nil || !applied.Wrote || !slices.Equal(preview.Changes, applied.Changes) {
						t.Fatalf("preview and apply diverged: preview error %v, apply error %v, wrote %t", previewErr, applyErr, applied.Wrote)
					}
					if read(t, root, name) != body {
						t.Fatal("proven direct output changed source bytes")
					}
					absent(t, root, transactionPath)
				})
			}
		})
	}
}

func TestMarkdownBoundariesAcrossConversion(t *testing.T) {
	const direct = "\r\n~~~sh\r\nprintf '%s' 'tessl label'\r\n~~~"
	const intro = "From the root of the checkout containing this file:\r\n~~~sh\r\n"
	const lint = intro + "tessl plugin lint .\r\n"
	const valid = intro + "acr validate .\r\n"
	const closeFence = "~~~\r\n"
	const lintRefusal = "line 3: Tessl plugin lint is not a proven standalone validation of the selected repository-root package"
	const htmlLintRefusal = "line 5: Tessl plugin lint is not a proven standalone validation of the selected repository-root package"
	const malformedGeneric = "</note-label>\r "
	const recoveredRoot = malformedGeneric + "\r\n# Résumé\r\n"
	const html = "<div>Résumé</div>\r\n"
	const nestedHTML = "- <div>\r\n"
	const nestedDirect = "  ~~~sh\r\n  printf '%s' 'München example: tessl plugin lint .'\r\n  ~~~\r\n"
	const paragraph = "Example\r\n"
	const payload = "\r \r\n"
	const blank = " \r\n"
	for _, tc := range []struct{ name, body, wantBody, refusal string }{
		{name: "generic end tag", body: "</span/>" + direct, wantBody: "</span/>" + direct},
		{name: "spaced generic end tag", body: "</span />" + direct, wantBody: "</span />" + direct},
		{name: "hyphenated generic end tag", body: "</note-label/>" + direct, wantBody: "</note-label/>" + direct},
		{name: "generic end tag with raw CR", body: malformedGeneric + direct, wantBody: malformedGeneric + direct},
		{name: "named end tag with raw CR", body: "</div\r>" + direct, wantBody: "</div\r>" + direct},
		{name: "recovered root instruction", body: recoveredRoot + lint + closeFence, wantBody: recoveredRoot + valid + closeFence},
		{name: "recovered fence with captured output", body: malformedGeneric + "\r\n~~~sh\r\nvalue=$(printf '%s' 'tessl label')\r\n~~~", refusal: "line 3: " + unresolvedShellContext},
		{name: "CR payload retains HTML", body: html + "\r \r\n" + lint + closeFence, refusal: htmlLintRefusal},
		{name: "tab and CRLF end HTML", body: html + "\t\r\n" + lint + closeFence, wantBody: html + "\t\r\n" + valid + closeFence},
		{name: "CR payload denies root authority", body: paragraph + payload + lint + "~~~", refusal: htmlLintRefusal},
		{name: "real blank grants root authority", body: paragraph + blank + lint + "~~~", wantBody: paragraph + blank + valid + "~~~"},
		{name: "CR payload keeps inline HTML inert", body: paragraph + payload + "<span>" + direct, wantBody: paragraph + payload + "<span>" + direct},
		{name: "real blank opens HTML and denies shell proof", body: paragraph + blank + "<span>" + direct, refusal: "line 5: Tessl operation is selected at runtime and has no established ACR command contract"},
		{name: "CR payload retains HTML in a list", body: nestedHTML + "  \r \t\r\n" + nestedDirect, refusal: "line 4: Tessl plugin lint has an unresolved validation target"},
		{name: "real blank ends HTML in a list", body: nestedHTML + "  \t\r\n" + nestedDirect, wantBody: nestedHTML + "  \t\r\n" + nestedDirect},
		{name: "root lint with CR in fence info", body: strings.Replace(lint, "~~~sh", "~~~sh\r", 1) + closeFence, refusal: lintRefusal},
		{name: "root lint with CR at fence body edge", body: strings.Replace(lint, "lint .", "lint .\r", 1) + closeFence, refusal: lintRefusal},
		{name: "embedded CR", body: lint + "~~~\r \r\n", refusal: lintRefusal},
		{name: "double CR before real closer", body: lint + "~~~\r\r\n~~~\t\r\n", refusal: lintRefusal},
		{name: "bare CR at EOF", body: lint + "~~~\r", refusal: lintRefusal},
		{name: "real CRLF closer", body: lint + "~~~\t\r\n", wantBody: valid + "~~~\t\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit","skills":["skills/check"]}`+"\n", 0o644)
			put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
			const name = "README.md"
			put(t, root, name, tc.body, 0o644)
			before := treeAt(t, root)
			opts := Options{PackageRoot: root, Repository: "https://github.com/destination/nebula", DryRun: true}
			preview, previewErr := Convert(opts)
			if preview.Wrote || !matches(before, treeAt(t, root)) {
				t.Fatal("preview changed source")
			}
			assertCorrection14NoResidue(t, root)
			opts.DryRun = false
			applied, applyErr := Convert(opts)
			if tc.refusal != "" {
				refusedInstruction(t, root, name, before, preview, previewErr)
				refusedInstruction(t, root, name, before, applied, applyErr)
				want := []Blocker{{Path: name, Reason: tc.refusal}}
				if !reflect.DeepEqual(blockerReasons(preview.Blockers), want) || !reflect.DeepEqual(blockerReasons(applied.Blockers), want) {
					t.Fatalf("preview blockers %v, apply blockers %v; want %v", preview.Blockers, applied.Blockers, want)
				}
				return
			}
			if previewErr != nil || applyErr != nil || !applied.Wrote || !slices.Equal(preview.Changes, applied.Changes) {
				t.Fatalf("preview error %v, apply error %v, wrote %t, plan agreement %t", previewErr, applyErr, applied.Wrote, slices.Equal(preview.Changes, applied.Changes))
			}
			if got := read(t, root, name); got != tc.wantBody {
				t.Fatalf("got README %q; want %q", got, tc.wantBody)
			}
			absent(t, root, transactionPath)
		})
	}
}

func TestKnownRootInstructionsRewriteOnlyCommandSpans(t *testing.T) {
	const intro = "From the root of the checkout containing this file:"
	const source = "Résumé\r\n\r\n" + intro + "\t\r\n\r\n~~~bash\r\n  tessl plugin lint .  \r\n~~~\r\n\r\n" +
		"Run `tessl plugin lint` from the root of the checkout containing this file.\r\n# Fin"
	const want = "Résumé\r\n\r\n" + intro + "\t\r\n\r\n~~~bash\r\n  acr validate .  \r\n~~~\r\n\r\n" +
		"Run `acr validate .` from the root of the checkout containing this file.\r\n# Fin"
	got, reason := producerInstructions("README.md", fileState{Content: []byte(source)}, false, true, false, sourceSpan{})
	if reason != "" || string(got) != want {
		t.Fatalf("got %q and reason %q; want %q with no refusal", got, reason, want)
	}
}

func TestInstructionProseAndNoticesStayOrdinary(t *testing.T) {
	root, opts := fixture(t)
	bodies := map[string]string{
		"plugins/orbit/skills/check/SKILL.md":  "# Check\n\nHistorical Tessl metadata lived in the `.tessl-plugin` directory beside `plugin.json`.\n\n- Step one\n\n    The retired .tessl-plugin directory is history, not a runtime path.\n\n```sh\nprintf 'no metadata dependency\\n'\n```\n",
		"plugins/orbit/skills/check/notes.md":  "# Notes\n    .tessl-plugin-backup/plugin.json is a distinct directory kept by hand.\n",
		"plugins/orbit/skills/check/NOTICE.md": "Attribution for the original author.\n\n```text\n.tessl-plugin/README documented the first release.\n```\n",
		"plugins/orbit/README.md":              "See https://example.test/archive/.tessl-plugin and the `.tessl-plugin` history section.\n",
	}
	for name, body := range bodies {
		put(t, root, name, body, 0o644)
	}
	report, err := Convert(opts)
	if err != nil || !report.Wrote {
		t.Fatalf("ordinary prose, mention or notice blocked: %+v %v", report, err)
	}
	for name, body := range bodies {
		if read(t, root, name) != body {
			t.Fatalf("prose/notice changed: %s", name)
		}
	}
}

func TestCorrection14MarkdownExclusionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		refuse     bool
	}{
		{"quote", "> Run `echo .tessl-plugin`.\n", false},
		{"quote fence", "> ```sh\n> echo .tessl-plugin\n> ```\n", false},
		{"html", "<div>\nRun `echo .tessl-plugin`.\n</div>\n", false},
		{"html in list", "- Note:\n\n  <div>\n  Run `echo .tessl-plugin`.\n  </div>\n", false},
		{"quote ends", "> historical\n\nRun `echo .tessl-plugin`.\n", true},
		{"html ends", "<div>\nordinary\n</div>\n\nRun `echo .tessl-plugin`.\n", true},
		{"inline", "Run `echo .tessl-plugin`.\n", true},
		{"fenced", "```sh\necho .tessl-plugin\n```\n", true},
		{"indented", "\n    echo .tessl-plugin\n", true},
		{"quote literal", "> Run `tessl install origin/demo`.\n", true},
		{"html literal", "<div>\ntessl install origin/demo\n</div>\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			name := "plugins/orbit/skills/check/SKILL.md"
			put(t, root, name, tc.body, 0644)
			original := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				p, err := Prepare(opts)
				if tc.refuse {
					if err == nil {
						t.Fatal("executable or whole-text operation accepted")
					}
					if !matches(original, treeAt(t, root)) {
						t.Fatal("refusal mutation")
					}
					assertCorrection14NoResidue(t, root)
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if !matches(original, treeAt(t, root)) {
					t.Fatal("preview mutation")
				}
				if !dry {
					if _, err = p.Apply(); err != nil {
						t.Fatal(err)
					}
					assertCorrection14Applied(t, root, p)
					if read(t, root, name) != tc.body {
						t.Fatal("excluded context bytes changed")
					}
					current, err := Prepare(opts)
					if err != nil || !current.Report.Current {
						t.Fatalf("rerun %v", err)
					}
				}
			}
		})
	}
}

func TestInlineDiscoveryUsesCompleteCommand(t *testing.T) {
	const unsupported = "Tessl plugin lint is not a proven standalone validation of the selected repository-root package"
	for _, tc := range []struct{ name, body, reason string }{
		{"root command without arguments", "Run `te'ssl'` from the root of the checkout containing this file.", "line 1: " + unknownInvocation},
		{"single name mention", "Originally called `te'ssl'`.", ""},
		{"decoded lint spelling", "Run `te\\ssl plu'gin' lint .` from the root of the checkout containing this file.", "line 1: " + unsupported},
		{"multiline operation", "Try `te'ssl'\n\"$OPERATION\"`.", "line 1: " + unresolvedOperation},
		{"multiline target", "Try `tessl plugin\nlint \"$TARGET\"`.", "line 1: Tessl plugin lint has an unresolved validation target"},
		{"visible label", "See [`te'ssl' frobnicate`](guide).", "line 1: " + customInvocation},
		{"image inside link", "See [![`te'ssl' frobnicate`](image)](guide).", ""},
		{"literal operation inside image", "![`tessl install sample`](image).", "line 1: Tessl install leaves source identity, version selection and materialization unresolved"},
		{"directory check inside image", "![`cat .tessl-plugin`](image).", "line 1: " + retiredMetadataDependency},
		{"literal operation inside inline comment", "Try `: # tessl\r\ninstall sample`.", "line 1: Tessl install leaves source identity, version selection and materialization unresolved"},
		{"separate prose fragments", "The terms tessl `echo sample` install packages.", ""},
		{"link destination", "See [guide](</`cat '.tessl-plugin'/plugin.json`>).", ""},
		{"quoted example", "> Try `te'ssl'\n> frobnicate`.", ""},
		{"whole public URL", "See `curl https://github.com/example/orbit/.tessl-plugin/plugin.json`.", ""},
		{"partial URL evidence", "See `cat https://github.com/example/orbit/.'tessl-plugin'/plugin.json`.", "line 1: " + retiredMetadataDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := []byte(tc.body)
			got, reason := producerInstructions("README.md", fileState{Content: original}, false, true, false, sourceSpan{})
			if reason != tc.reason || string(got) != tc.body || string(original) != tc.body {
				t.Fatalf("got %q, reason %q; want original and %q", got, reason, tc.reason)
			}
		})
	}
}

// Existing parser tests assert the human-readable reason, while the planner
// also consumes structured source positions from the same scan.
func producerInstructions(name string, state fileState, notice, rootPackage, checkoutIgnore bool, include sourceSpan) ([]byte, string) {
	out, problem := inspectInstructions(name, state, notice, rootPackage, checkoutIgnore, include)
	if problem != nil {
		return out, problem.reason
	}
	return out, ""
}
