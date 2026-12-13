package migrate

import (
	"errors"
	"io/fs"
	"testing"
)

func TestUnreadableSkillMarkdownBesideRealChildSkill(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, declaration, unreadable, readable string
	}{
		{name: "declared skill", declaration: "skills/broken", unreadable: "skills/broken/SKILL.md", readable: "skills/broken/child/SKILL.md"},
		{name: "container child", declaration: "skills", unreadable: "skills/locked/SKILL.md", readable: "skills/good/SKILL.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const identity = "example/alpha"
			root := t.TempDir()
			writeTesslJSON(t, root, map[string]string{identity: "1.0.0"})
			seedAlpha(t, root, alphaPlugin(false, []string{tc.declaration}, ""))
			unreadable := pluginPath(identity, tc.unreadable)
			writeFile(t, root, unreadable, []byte("# Unreadable\n"), 0o644)
			writeFile(t, root, pluginPath(identity, tc.readable), []byte("# Readable\n"), 0o644)
			report, err := Inventory(failingReadFileSnapshot{DirectorySnapshot: openSnapshot(t, root), failPath: unreadable})
			if !errors.Is(err, fs.ErrPermission) || len(report.Packages) != 0 {
				t.Fatalf("unreadable SKILL.md: artifacts=%+v error=%v; want permission refusal without partial inventory", report.Packages, err)
			}
		})
	}
}
