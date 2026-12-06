package producerconvert

import (
	"slices"
	"strings"
	"testing"
)

func TestNamesLegacyMount(t *testing.T) {
	for _, tc := range []struct {
		operand string
		want    bool
	}{
		{".tessl/plugins", true},
		{".tessl//./plugins/foreign/orbit", true},
		{"./example checkout /.tessl/plugins/foreign/orbit", true},
		{".tessl/sample/../plugins/foreign/orbit", true},
		{".tessl/plugins/../cache", true},
		{`C:\Example Checkout\.TESSL\Plugins\foreign\orbit`, true},
		{"file:///tmp/.tessl/plugins/foreign/orbit", true},
		{"https://example.org/.tessl/plugins/foreign/orbit", false},
		{"skills/tessl-helper/plugins", false},
		{".tessl-other/plugins/foreign/orbit", false},
		{".tessl/plugins-other/foreign/orbit", false},
		{".tessl/other/plugins/foreign/orbit", false},
	} {
		if got := namesLegacyMount(tc.operand); got != tc.want {
			t.Errorf("namesLegacyMount(%q) = %t, want %t", tc.operand, got, tc.want)
		}
	}
}

func TestActivationScopeProblem(t *testing.T) {
	for _, tc := range []struct {
		glob string
		want bool
	}{
		{"skills/tessl-helper/**", false},
		{"docs/**/guide?.md", false},
		{"docs/**/*", false},
		{"docs/*/**", false},
		{"packages/**/plugins-extra/**", false},
		{"docs/release!/*.md", false},
		{"docs/(release)/!notes?.md", false},
		{"./skills/*/*.json", false},
		{"*.go", false},
		{".tessl*/plugins/**", true},
		{".te?sl/pl?gins/**", true},
		{"packages/sample/**/.tessl*/**", true},
		{"packages/*/**/plugins/**", true},
		{"packages/**/plugins/**", true},
		{"packages/**/pl?gins/**", true},
		{"./**/*.py", true},
		{"*.json", true},
		{"[.]tessl/plugins/**", true},
		{"{src,lib}/**", true},
		{"!docs/*.md", true},
		{"docs/!(draft)/*.md", true},
		{"docs/@(draft|release)/*.md", true},
		{"docs//*.md", true},
		{"docs/a**b.md", true},
	} {
		if problem := activationScopeProblem(tc.glob); (problem != "") != tc.want {
			t.Errorf("activationScopeProblem(%q) = %q, want refusal %t", tc.glob, problem, tc.want)
		}
	}
}

func TestNamesLegacyMountGlob(t *testing.T) {
	for _, tc := range []struct {
		operand string
		want    bool
	}{
		{"/tmp/example/.tessl*/plugins/foreign/orbit/**", true},
		{"//example/share/.tessl*/**/pl?gins/**", true},
		{`C:\Example Checkout\.TESSL*\Plugins\foreign\orbit`, true},
		{"file:///tmp/.tessl*/plugins/**", true},
		{".tessl*//./sample/../pl?gins/**", true},
		{"/tmp/[example]/.tessl*/plugins/[a-z]/**", true},
		{".tessl*/plugins/../cache", true},
		{"https://example.org/.tessl*/plugins/**", false},
		{"/tmp/.tessl-other*/plugins/**", false},
		{"/tmp/.tessl*/other/plugins/**", false},
		{"/tmp/.tessl*/../plugins/**", false},
		{"/tmp/.tessl*/ plugins/**", false},
		{"/tmp/[.]tessl/plugins/**", false},
		{"/tmp/**/plugins/**", true},
		{"/tmp/**/**/plugins/**", true},
		{"/tmp/.tessl*/**", true},
		{"/tmp/**/plugins-extra/**", false},
		{"/tmp/**/*", false},
		{"/tmp/*/**", false},
		{"/tmp/*/**/pl?gins/**", true},
	} {
		if got := namesLegacyMountGlob(tc.operand); got != tc.want {
			t.Errorf("namesLegacyMountGlob(%q) = %t, want %t", tc.operand, got, tc.want)
		}
	}
}

func TestRecursiveMountGlobPyrightConversion(t *testing.T) {
	root := t.TempDir()
	put(t, root, ".tessl-plugin/plugin.json", `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
	put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
	put(t, root, "skills/check/check.py", "value = 1\n", 0o644)
	const config = "pyrightconfig.json"
	opts := Options{PackageRoot: root, Repository: "https://github.com/destination/nebula"}
	for _, glob := range []string{"/workspace/**/plugins/example/orbit/**", "skills/**/pl?gins/**", "skills/.tessl*/**/*.py"} {
		t.Run(glob, func(t *testing.T) {
			put(t, root, config, "{\n  \"include\": [\n    \""+glob+"\"\n  ]\n}\n", 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				refusedInstruction(t, root, config, before, report, err)
				if len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0].Reason, "without naming its exact installation path") || !slices.Equal(report.Blockers[0].Lines, []int{3}) {
					t.Fatalf("dry=%t: expected uncertain include on line 3, got %+v", dry, report.Blockers)
				}
			}
		})
	}
	const ordinary = `{"include":["skills/check/**/*",".tessl/plugins/example/orbit/skills/check/**/*.py"]}`
	put(t, root, config, ordinary, 0o644)
	const want = `{"include":["skills/check/**/*","skills/check/**/*.py"]}`
	if report, err := Convert(opts); err != nil || !report.Wrote || read(t, root, config) != want {
		t.Fatalf("expected the ordinary glob preserved and only the exact prefix rewritten: %+v, %v", report.Blockers, err)
	}
}

func TestRecursiveMountGlobActivationConversion(t *testing.T) {
	root, opts := fixture(t)
	put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check","skills/inspect"],"rules":["rules/during.md"]}`, 0o644)
	const rule = "plugins/orbit/rules/during.md"
	const header = "---\nalwaysApply: false\napplyTo: "
	const body = " — editing\n---\n# Rule\n"
	put(t, root, rule, header+"packages/**/plugins/**"+body, 0o644)
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		refusedInstruction(t, root, rule, before, report, err)
		if len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0].Reason, "may select a nested Tessl mount") || !slices.Equal(report.Blockers[0].Lines, []int{3}) {
			t.Fatalf("dry=%t: expected uncertain activation on line 3, got %+v", dry, report.Blockers)
		}
	}
	const ordinary = "packages/**/plugins-extra/**"
	put(t, root, rule, header+ordinary+body, 0o644)
	if report, err := Convert(opts); err != nil || !report.Wrote || !strings.Contains(read(t, root, "agent-plugin.yaml"), ordinary) {
		t.Fatalf("expected ordinary activation to survive unchanged: %+v, %v", report.Blockers, err)
	}
}
