package packageref

import (
	"strings"
	"testing"
)

func TestRebasePythonReferences(t *testing.T) {
	const source = "value = \"\"\"See skills/alpha/ as data.\"\"\"\n" +
		"def describe():\n" +
		"    \"\"\"See @PATH@ for details.\"\"\"\n" +
		"    \"\"\"See skills/alpha/ as a later string.\"\"\"\n"
	refs := SkillReferences{Rebases: []SkillRebase{{SourceRoot: "skills/alpha", NativeRoot: ".codex/skills/installed"}}}
	for _, tc := range []struct{ path, want string }{
		{"skills/alpha/", ".codex/skills/installed/"},
		{"skills/alpha", "skills/alpha"},
		{"skills/alpha/tools/", "skills/alpha/tools/"},
		{"skills/alpha/ skills/alpha/", "skills/alpha/ skills/alpha/"},
		{"(skills/alpha/)", "(skills/alpha/)"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			body := strings.Replace(source, "@PATH@", tc.path, 1)
			if got := string(RebasePackageReferences([]byte(body), refs)); got != body {
				t.Fatalf("generic rebase changed Python strings: %q", got)
			}
			if got, want := string(RebasePythonReferences([]byte(body), refs)), strings.Replace(source, "@PATH@", tc.want, 1); got != want {
				t.Fatalf("Python rebase = %q, want %q", got, want)
			}
		})
	}
}
