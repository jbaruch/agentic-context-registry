package producerconvert

import "testing"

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
		{"docs/release!/*.md", false},
		{"docs/(release)/!notes?.md", false},
		{"./skills/*/*.json", false},
		{"*.go", false},
		{".tessl*/plugins/**", true},
		{".te?sl/pl?gins/**", true},
		{"packages/sample/**/.tessl*/**", true},
		{"packages/*/**/plugins/**", true},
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
		{"/tmp/**/plugins/**", false},
		{"/tmp/.tessl*/**", false},
	} {
		if got := namesLegacyMountGlob(tc.operand); got != tc.want {
			t.Errorf("namesLegacyMountGlob(%q) = %t, want %t", tc.operand, got, tc.want)
		}
	}
}
