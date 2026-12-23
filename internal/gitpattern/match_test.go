package gitpattern

import "testing"

func TestMatch(t *testing.T) {
	for _, tc := range []struct {
		pattern, name    string
		folded, pathname bool
		want             bool
	}{
		{"skills/**/tests", "skills/a/b/tests", false, true, true},
		{"**/tests", "tests", false, true, true},
		{"skills/*/tests", "skills/a/b/tests", false, true, false},
		{"*.test.mjs", "a/b.test.mjs", false, false, true},
		{"*.py[co]", "x.pyc", false, false, true},
		{"*.py[co]", "x.pyd", false, false, false},
		{"README", "readme", true, false, true},
		{"README", "readme", false, false, false},
	} {
		if got := Match(tc.pattern, tc.name, tc.folded, tc.pathname); got != tc.want {
			t.Errorf("Match(%q, %q, folded=%v, pathname=%v) = %v, want %v", tc.pattern, tc.name, tc.folded, tc.pathname, got, tc.want)
		}
	}
}
