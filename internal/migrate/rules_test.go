package migrate

import (
	"slices"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestRuleActivationFromSourceFrontmatter(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	seedAlpha(t, root, alphaPlugin(false, []string{"skills/review-change"}, ""))
	// Both wrappers start with alwaysApply:true. Source frontmatter still
	// decides activation, and only a changed remainder is drift.
	writeCursorMDC(t, root, "example/alpha", "paths-rule", ruleSource(t, root, "example/alpha", "paths-rule"))
	writeCursorMDCMutated(t, root, "example/alpha", "always-rule", ruleSource(t, root, "example/alpha", "always-rule"), func(content []byte) []byte {
		return append(content, []byte("hand-edited\n")...)
	})

	rules := normalizeTestRules(t, root, "example/alpha")
	for _, tc := range []struct {
		id     string
		mode   manifest.ActivationMode
		paths  []string
		reason string
	}{
		{id: "always-rule", mode: manifest.ActivationAlways, reason: reasonMdcDrift},
		{id: "paths-rule", mode: manifest.ActivationPaths, paths: []string{"*.go"}},
	} {
		rule := ruleByID(t, rules, tc.id)
		if rule.Activation.Mode != tc.mode || !slices.Equal(rule.Activation.Paths, tc.paths) ||
			rule.Ambiguous != (tc.reason != "") || rule.Reason != tc.reason {
			t.Errorf("%s = %+v, want %q activation, paths %v and reason %q", tc.id, rule, tc.mode, tc.paths, tc.reason)
		}
	}
	losses := ruleByID(t, rules, "paths-rule").Lossy
	if len(losses) != 2 || !slices.Contains(losses, lossyDescription) || !slices.Contains(losses, droppedProse("Go files")) {
		t.Fatalf("paths-rule losses = %v, want description and dropped applyTo prose", losses)
	}
}

func normalizeTestRules(t *testing.T, root, identity string) []NormalizedRule {
	t.Helper()
	install := installByIdentity(t, loadTestInstalls(t, root), identity)
	rules, err := NormalizeRules(openSnapshot(t, root), install)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func ruleByID(t *testing.T, rules []NormalizedRule, id string) NormalizedRule {
	t.Helper()
	for _, rule := range rules {
		if rule.ID == id {
			return rule
		}
	}
	t.Fatalf("missing rule %s in %#v", id, rules)
	return NormalizedRule{}
}
