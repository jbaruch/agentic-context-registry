package publish

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// TestExcludedSkillFilesStayOutOfArchiveAndHash publishes a skill whose tests
// are committed beside it, then hashes the package as each consumer sees it.
func TestExcludedSkillFilesStayOutOfArchiveAndHash(t *testing.T) {
	root := t.TempDir()
	manifestBytes := "schemaVersion: 4\nname: owner/plugin\nversion: 1.2.3\nsource:\n  repository: https://github.com/owner/plugin\n" +
		"exclude:\n  - \"skills/**/tests/\"\n  - \"*.test.mjs\"\n" +
		"artifacts:\n  skills:\n    - id: demo\n      path: skills/demo\n"
	contents := map[string]string{
		manifest.Filename:                  manifestBytes,
		"skills/demo/SKILL.md":             "---\nname: demo\ndescription: Demo skill.\n---\n",
		"skills/demo/scripts/run.mjs":      "export {}\n",
		"skills/demo/scripts/run.test.mjs": "import './run.mjs'\n",
		"skills/demo/tests/test_run.py":    "def test_run(): pass\n",
	}
	files := map[string]File{}
	for name, content := range contents {
		writeHostileFile(t, root, name, content)
		files[name] = File{Path: name, Mode: 0o644, Content: []byte(content)}
	}
	identity := Identity{Tag: "v1.2.3", Commit: strings.Repeat("a", 40)}
	source := &fakeGitSource{clean: true, head: identity.Commit, tags: []string{identity.Tag}, files: files}
	prepared, err := newBuilder(source, NewGate(), "test").Prepare(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}

	names := tarEntryNames(t, prepared.Assets.Archive.Bytes)
	for _, name := range []string{"skills/demo/tests/test_run.py", "skills/demo/scripts/run.test.mjs"} {
		if slices.Contains(names, "plugin-1.2.3/"+name) {
			t.Errorf("archive contains excluded %s: %q", name, names)
		}
	}
	if !slices.Contains(names, "plugin-1.2.3/skills/demo/scripts/run.mjs") {
		t.Errorf("archive omits kept skill file: %q", names)
	}

	// A release archive holds only selected files. A GitHub tarball install
	// holds the whole tagged tree, excluded files included.
	extracted := t.TempDir()
	if err := dependency.ExtractPackageArchive(prepared.Assets.Archive.Bytes, extracted); err != nil {
		t.Fatal(err)
	}
	for _, packageRoot := range []string{extracted, root} {
		value, err := manifest.Load(packageRoot)
		if err != nil {
			t.Fatal(err)
		}
		if hash, err := dependency.HashPackageFiles(packageRoot, value); err != nil || hash != prepared.Assets.Evidence.ContentHash {
			t.Errorf("consumer hash of %s = %s, %v; published %s", packageRoot, hash, err, prepared.Assets.Evidence.ContentHash)
		}
	}
}
