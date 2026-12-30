package producerconvert

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/eval"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

const fixturePublisher = `name: Publish
permissions:
  contents: write
  pull-requests: write
on:
  push:
    branches: [main]
jobs:
  publish:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: tesslio/patch-version-publish@v1
        with:
          token: ${{ secrets.TESSL_TOKEN }}
          path: plugins/orbit
`
const independentTestJob = `  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: ./tests/run.sh
`

func put(t *testing.T, root, name, body string, mode os.FileMode) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filename, mode); err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T) (string, Options) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit","author":{"name":"Original author"},"license":"MIT","skills":["skills/inspect","skills/check"]}`+"\n", 0o644)
	put(t, root, "plugins/orbit/.tesslignore", "tests/\n", 0o644)
	put(t, root, "plugins/orbit/skills/inspect/SKILL.md", "# Inspect\nRun `.tessl/plugins/upstream/orbit/skills/check/check.sh`.\nRead [data](skills/check/data.txt).\nForeign `.tessl/plugins/foreign/tools/skills/check/check.sh`.\n", 0o644)
	put(t, root, "plugins/orbit/skills/check/SKILL.md", "# Check\nRun `skills/check/check.sh`.\n", 0o644)
	put(t, root, "plugins/orbit/skills/check/check.sh", "#!/bin/sh\nset -eu\nprintf 'orbit-ok\\n'\n", 0o751)
	put(t, root, "plugins/orbit/skills/check/data.txt", "fixed data\n", 0o640)
	put(t, root, "plugins/orbit/skills/check/LICENSE", "Original notice, verbatim.\n", 0o644)
	put(t, root, ".github/workflows/publish.yml", fixturePublisher+independentTestJob, 0o644)
	put(t, root, "AGENTS.md", "Run tessl install foreign/tools. Preserve me.\n", 0o644)
	put(t, root, "tessl.json", `{"dependencies":{"foreign/tools":{"version":"9.8.7"}}}`, 0o644)
	put(t, root, ".tessl/plugins/foreign/tools/foreign.txt", "foreign installed content\n", 0o644)
	return root, Options{PackageRoot: filepath.Join(root, "plugins/orbit"), Repository: "https://github.com/destination/nebula"}
}

func TestNestedPackageExcludeUsesLiteralPrefix(t *testing.T) {
	for _, selected := range []string{"plugins/[slug]", "!slug", " slug"} {
		t.Run(selected, func(t *testing.T) {
			root, opts := selfInstallFixture(t, selected)
			put(t, root, selected+"/.tesslignore", "/skills/check/*.tmp\n", 0o644)
			ignored := selected + "/skills/check/local.tmp"
			kept := selected + "/skills/check/data.txt"
			put(t, root, ignored, "local notes\n", 0o644)
			put(t, root, kept, "fixed data\n", 0o644)

			if report, err := Convert(opts); err != nil {
				t.Fatalf("conversion failed: %v\n%s", err, FormatText(report))
			}
			_, files, err := manifest.LoadListed(root, nil)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(files, ignored) {
				t.Fatalf("converted package publishes excluded file %q", ignored)
			}
			if !slices.Contains(files, kept) {
				t.Fatalf("converted package omits neighboring skill file %q", kept)
			}
		})
	}
}

func treeAt(t *testing.T, root string) tree {
	t.Helper()
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	result := tree{}
	err = fs.WalkDir(r.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." {
			return nil
		}
		if excluded(name) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		state := fileState{Mode: uint32(info.Mode().Perm()), Directory: entry.IsDir()}
		if entry.Type()&fs.ModeSymlink != 0 {
			state.Link, err = r.Readlink(name)
		} else if !entry.IsDir() {
			state, err = readState(r, name)
		}
		if err != nil {
			return err
		}
		result[name] = state
		return nil
	})
	closeErr := r.Close()
	if err != nil || closeErr != nil {
		t.Fatal(errors.Join(err, closeErr))
	}
	return result
}
func read(t *testing.T, root, name string) string {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}
func absent(t *testing.T, root, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists or unreadable: %v", name, err)
	}
}

func TestCleanNestedPlanApplyAndRerun(t *testing.T) {
	root, opts := fixture(t)
	if err := os.Symlink("plugins/orbit/skills/inspect/SKILL.md", filepath.Join(root, "README.md")); err != nil {
		t.Fatal(err)
	}
	before := treeAt(t, root)
	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Wrote || preview.Current || preview.Package != "destination/nebula" || preview.Version != "2.3.4" {
		t.Fatalf("preview=%+v", preview)
	}
	if !matches(before, treeAt(t, root)) {
		t.Fatal("dry run mutated source")
	}
	absent(t, root, ReceiptPath)
	absent(t, root, transactionPath)
	if len(preview.Changes) == 0 || !strings.Contains(FormatText(preview), "--- a/agent-plugin.yaml") {
		t.Fatal("preview omits exact manifest diff")
	}
	var sawReceipt, sawRewrite, sawRetirement bool
	for _, c := range preview.Changes {
		switch c.Path {
		case ReceiptPath:
			sawReceipt = c.Operation == "create" && c.AfterMode == 0o600
		case "plugins/orbit/skills/inspect/SKILL.md":
			sawRewrite = strings.Contains(c.Before, ".tessl/plugins/upstream/orbit/") && strings.Contains(c.After, "plugins/orbit/skills/check/check.sh") && c.BeforeMode == c.AfterMode
		case "plugins/orbit/.tessl-plugin/plugin.json":
			sawRetirement = c.Operation == "remove" && c.After == ""
		}
	}
	if !sawReceipt || !sawRewrite || !sawRetirement {
		t.Fatal("preview omits receipt, rewrite or retirement")
	}
	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !applied.Wrote {
		t.Fatal("apply wrote nothing")
	}
	for _, c := range preview.Changes {
		if c.Operation == "remove" {
			absent(t, root, c.Path)
			continue
		}
		if got := read(t, root, c.Path); got != c.After {
			t.Fatalf("%s differs from preview", c.Path)
		}
		st, err := os.Stat(filepath.Join(root, c.Path))
		if err != nil {
			t.Fatal(err)
		}
		if uint32(st.Mode().Perm()) != c.AfterMode {
			t.Fatalf("%s mode=%o", c.Path, st.Mode().Perm())
		}
	}
	m, err := manifest.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	_, files, err := manifest.LoadListed(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(files, preview.PublishedFiles) {
		t.Fatalf("actual inventory %v != %v", files, preview.PublishedFiles)
	}
	if m.Source.TesslIdentity != "" || m.Name != "destination/nebula" || m.Version != "2.3.4" {
		t.Fatalf("manifest=%+v", m)
	}
	if !strings.Contains(read(t, root, manifest.Filename), `# Original author.name: "Original author"`) {
		t.Fatal("attribution lost")
	}
	if !strings.HasSuffix(read(t, root, ".github/workflows/publish.yml"), independentTestJob) {
		t.Fatal("independent test bytes changed")
	}
	for _, name := range []string{"AGENTS.md", "tessl.json", "plugins/orbit/skills/check/LICENSE", "plugins/orbit/skills/check/check.sh", "plugins/orbit/skills/check/data.txt"} {
		if got := read(t, root, name); got != string(before[name].Content) {
			t.Fatalf("unrelated %s changed", name)
		}
	}
	if read(t, root, ".tessl/plugins/foreign/tools/foreign.txt") != "foreign installed content\n" {
		t.Fatal("foreign content changed")
	}
	after := treeAt(t, root)
	repeated, err := Convert(opts)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.Wrote || !repeated.Current || !matches(after, treeAt(t, root)) {
		t.Fatal("rerun was not inert")
	}
	opts.DryRun = true
	again, err := Convert(opts)
	if err != nil || !again.Current || again.Wrote {
		t.Fatalf("repeat dry-run=%+v %v", again, err)
	}
	absent(t, root, transactionPath)
}

func TestDeclaredMarkdownPathsPreviewAndApply(t *testing.T) {
	root, opts := fixture(t)
	const plugin = "plugins/orbit/"
	const rule = "rules/context.md"
	const pipeRule = "|rules/pipe.md"
	const escapedSkillFile = `skills/check/a\|b.txt`
	const spaceSkillFile = "skills/check/present file.txt"
	const foldedRule = "rules/folded.md"
	const docs = plugin + "skills/check/reference.md"
	const unchanged = plugin + "skills/check/unchanged.md"
	put(t, root, plugin+".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/inspect","skills/check"],"rules":{"context":{"rules":"rules/context.md"},"pipe":{"rules":"|rules/pipe.md"},"folded":{"rules":" rules/folded.md"}}}`, 0o644)
	for _, name := range []string{rule, pipeRule, " " + foldedRule} {
		put(t, root, plugin+name, "---\nalwaysApply: true\n---\n# Context\n", 0o644)
	}
	put(t, root, plugin+"skills/check/a|b.txt", "fixed data\n", 0o644)
	put(t, root, plugin+spaceSkillFile, "space-bearing file\n", 0o640)
	const table = "| Reference | Note |\r\n| --- | --- |\r\n"
	const keep = "Keep **`" + plugin + rule + "`**.\r\n" +
		"Also keep `https://example.test/" + rule + "`, `other/" + rule + "`, and `" + rule + ".bak`.\r\n" +
		"Keep prefix=https://example.test/`" + rule + "` and prefix=https://example.test/`.tessl/plugins/upstream/orbit/rules/missing.md`.\r\n" +
		"Example: `cat other/" + rule + "`.\r\n\r\n" +
		"Also keep [scheme](//example.test/`" + rule + "`) and [angle](<https://example.test/view `" + rule + "`>).\r\n" +
		"Keep [relative](assets/`skills/check/check.sh`) and [owned-looking](skills/check/check.sh`suffix).\r\n" +
		"Keep [a reference][asset] and ![a picture](assets/`" + rule + "`).\r\n\r\n" +
		"[asset]: assets/`" + rule + "`\r\n\r\n" +
		"Example: ``echo\r\n`" + rule + "` ``.\r\n\r\n" +
		"Example: `cat\r\nskills/check/check.sh`.\r\n\r\n" +
		"> Example: ``cat\r\n> skills/check/check.sh\r\n> ``.\r\n\r\n" +
		"Keep ``\n" + plugin + rule + " `` and `` " + plugin + rule + "\r\n``.\r\n\r\n" +
		table + "| `" + plugin + "\\" + pipeRule + "` | unchanged |\r\n"
	const beforeDoc = "Résumé: (`` " + rule + " ``) and `.tessl/plugins/upstream/orbit/" + rule + "`.\r\n\r\n" +
		"> Read ```" + rule + "``` for details.\r\n\r\n" +
		"See [`" + rule + "`](assets/`" + rule + "`) and [data](skills/check/data.txt).\r\n\r\n" +
		"Before [*fragment*](skills/check/data.txt#entry \"Keep this title\") and [encoded]( <skills/check/data.txt#part%20one#tail>) after.\r\n" +
		"Read `` " + spaceSkillFile + " ``.\r\n\r\n" + keep
	const structuralBefore = "See [site](https://example.test/)—`" + rule + "` and <https://example.test/>—`" + rule + "`.\r\n\r\n" +
		"See prefix=https://example.test/[`" + rule + "`](assets/note.md)—`" + rule + "`.\r\n" +
		"See ![https://example.test/](assets/note.md)—`" + rule + "`.\r\n" +
		"See prefix=https://example.test/`part end`/`" + rule + "` and `https://example.test/`/`" + rule + "`.\r\n\r\n" +
		"Read ``\n" + rule + " `` here.\n\n" +
		"Read ``\r\n" + foldedRule + "`` here.\r\n\r\n" +
		"> - Read ``\r\n>   " + rule + " `` and `` " + rule + "\r\n>   `` here.\r\n\r\n" +
		table + "| `.tessl/plugins/upstream/orbit/\\" + pipeRule + "` | installed alias |\r\n" +
		"| [`\\" + pipeRule + "`](assets/note.md) | relative alias |\r\n" +
		"| `.tessl/plugins/upstream/orbit/" + escapedSkillFile + "` | installed alias |\r\n" +
		"|prefix=https://example.test/|`" + rule + "`|\r\n\r\n"
	const afterDoc = "Résumé: (`` " + plugin + rule + " ``) and `" + plugin + rule + "`.\r\n\r\n" +
		"> Read ```" + plugin + rule + "``` for details.\r\n\r\n" +
		"See [`" + plugin + rule + "`](assets/`" + rule + "`) and [data](" + plugin + "skills/check/data.txt).\r\n\r\n" +
		"Before [*fragment*](" + plugin + "skills/check/data.txt#entry \"Keep this title\") and [encoded]( <" + plugin + "skills/check/data.txt#part%20one#tail>) after.\r\n" +
		"Read `` " + plugin + spaceSkillFile + " ``.\r\n\r\n" + keep
	const structuralAfter = "See [site](https://example.test/)—`" + plugin + rule + "` and <https://example.test/>—`" + plugin + rule + "`.\r\n\r\n" +
		"See prefix=https://example.test/[`" + plugin + rule + "`](assets/note.md)—`" + plugin + rule + "`.\r\n" +
		"See ![https://example.test/](assets/note.md)—`" + plugin + rule + "`.\r\n" +
		"See prefix=https://example.test/`part end`/`" + plugin + rule + "` and `https://example.test/`/`" + plugin + rule + "`.\r\n\r\n" +
		"Read ``\n" + plugin + rule + " `` here.\n\n" +
		"Read ``" + plugin + "\r\n" + foldedRule + "`` here.\r\n\r\n" +
		"> - Read ``\r\n>   " + plugin + rule + " `` and `` " + plugin + rule + "\r\n>   `` here.\r\n\r\n" +
		table + "| `" + plugin + "\\" + pipeRule + "` | installed alias |\r\n" +
		"| [`" + plugin + "\\" + pipeRule + "`](assets/note.md) | relative alias |\r\n" +
		"| `" + plugin + escapedSkillFile + "` | installed alias |\r\n" +
		"|prefix=https://example.test/|`" + plugin + rule + "`|\r\n\r\n"
	put(t, root, docs, structuralBefore+beforeDoc, 0o640)
	put(t, root, unchanged, keep, 0o644)
	before := treeAt(t, root)
	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || !matches(before, treeAt(t, root)) {
		t.Fatalf("preview must succeed without writes: %+v, %v", preview.Blockers, err)
	}
	absent(t, root, ReceiptPath)
	absent(t, root, transactionPath)
	for _, path := range []string{plugin + "skills/check/data.txt", plugin + spaceSkillFile} {
		if !slices.Contains(preview.PublishedFiles, path) {
			t.Fatalf("mapped target %q missing from publication inventory", path)
		}
	}
	found := false
	for _, change := range preview.Changes {
		switch change.Path {
		case unchanged:
			t.Fatalf("identity mapping was scheduled for a write: %+v", change)
		case docs:
			if change.After != structuralAfter+afterDoc {
				t.Fatalf("preview changed bytes outside a path prefix: %q", change.After)
			}
			found = change.Operation == "modify" && change.Before == structuralBefore+beforeDoc && change.BeforeMode == 0o640 && change.AfterMode == 0o640
		}
	}
	if !found {
		t.Fatal("preview did not preserve the original bytes around each path")
	}
	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) || !slices.Equal(preview.PublishedFiles, applied.PublishedFiles) {
		t.Fatalf("apply did not match preview: %+v, %v", applied.Blockers, err)
	}
	after := treeAt(t, root)
	if string(after[docs].Content) != structuralAfter+afterDoc || after[docs].Mode != 0o640 || !reflect.DeepEqual(after[unchanged], before[unchanged]) {
		t.Fatal("applied Markdown differs from the expected bytes or modes")
	}
	absent(t, root, transactionPath)
}

func TestMarkdownLinkDestinationWithLiteralBacktick(t *testing.T) {
	root, opts := fixture(t)
	const path = "skills/check/a`b.txt"
	const mapped = "plugins/orbit/" + path
	const doc = "plugins/orbit/skills/check/reference.md"
	const fileBody = "sample data\n"
	const prefix = "Résumé: [*data*]("
	// Conversion moves only two declared-file destinations: the exact whole-destination
	// [*data*] link and the [fragment] link whose pre-fragment path is the declared
	// backtick-named file. The identity link already names the mapped path and the
	// external URL stays opaque, so both are byte-identical before and after.
	suffixFor := func(fragmentDest string) string {
		return " \"Keep this title\")—``" + mapped + "``.\r\n" +
			"Keep [identity](<" + mapped + ">), [fragment](" + fragmentDest + "#entry), and [external](https://example.test/" + path + ").\r\n" +
			"Contact reviewer.team+check@example.test or see https://example.test/guide.\r\n"
	}
	input := prefix + path + suffixFor(path)
	want := prefix + mapped + suffixFor(mapped)
	put(t, root, mapped, fileBody, 0o640)
	put(t, root, doc, input, 0o640)
	before := treeAt(t, root)

	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || !matches(before, treeAt(t, root)) {
		t.Fatalf("preview must succeed without writes: %+v, %v", preview.Blockers, err)
	}
	absent(t, root, ReceiptPath)
	absent(t, root, transactionPath)
	i := slices.IndexFunc(preview.Changes, func(change Change) bool { return change.Path == doc })
	if i < 0 {
		t.Fatalf("preview left the link destination %q stale, want %q", path, mapped)
	}
	if change := preview.Changes[i]; change.Before != input || change.After != want || change.BeforeMode != 0o640 || change.AfterMode != 0o640 {
		t.Fatalf("preview did not change only the exact link destination: %+v", change)
	}

	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
		t.Fatalf("apply did not match preview: %+v, %v", applied.Blockers, err)
	}
	after := treeAt(t, root)
	if file := after[doc]; string(file.Content) != want || file.Mode != 0o640 {
		t.Fatalf("applied Markdown bytes or mode differ: %q, %o", file.Content, file.Mode)
	}
	if file := after[mapped]; string(file.Content) != fileBody || file.Mode != 0o640 {
		t.Fatalf("mapped file is missing or differs: %q, %o", file.Content, file.Mode)
	}
	const native = ".codex/skills/check/a`b.txt"
	wantNative := prefix + native + " \"Keep this title\")—``" + native + "``.\r\n" +
		"Keep [identity](<" + native + ">), [fragment](" + native + "#entry), and [external](https://example.test/" + path + ").\r\n" +
		"Contact reviewer.team+check@example.test or see https://example.test/guide.\r\n"
	if got := packageref.RebaseMarkdownReferences(after[doc].Content, markdownSkillRebase("plugins/orbit/skills/check")); string(got) != wantNative {
		t.Fatalf("native Markdown = %q, want %q", got, wantNative)
	}
	absent(t, root, transactionPath)
}

func TestNestedProducerReadmePreservesAttachedMarkdownOperands(t *testing.T) {
	const readme = "plugins/orbit/README.md"
	const attached = "# Orbit\r\n\r\n" +
		"Read prefix[data](skills/check/data.txt).\r\n" +
		"Read préfixe`` skills/check/data.txt ``.\r\n" +
		"Read prefix`\"plugins/orbit/skills/check/data.txt\"`.\r\n"
	const input = attached +
		"Read `skills/check/data.txt`.\r\n" +
		"Compare prefix`` skills/check/data.txt\t.tessl/plugins/upstream/orbit/skills/check/data.txt ``.\r\n" +
		"Compare prefix`` \"plugins/orbit/skills/check/data.txt\"\t\".tessl/plugins/upstream/orbit/skills/check/data.txt\" ``.\r\n"
	const want = attached +
		"Read `plugins/orbit/skills/check/data.txt`.\r\n" +
		"Compare prefix`` skills/check/data.txt\tplugins/orbit/skills/check/data.txt ``.\r\n" +
		"Compare prefix`` \"plugins/orbit/skills/check/data.txt\"\t\"plugins/orbit/skills/check/data.txt\" ``.\r\n"
	root, opts := fixture(t)
	put(t, root, readme, input, 0o644)
	before := treeAt(t, root)

	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || !matches(before, treeAt(t, root)) {
		t.Fatalf("preview must succeed without writes: %+v, %v", preview.Blockers, err)
	}
	if !slices.ContainsFunc(preview.Changes, func(change Change) bool {
		return change.Path == readme && change.Before == input && change.After == want
	}) {
		t.Fatalf("preview did not preserve attached README operands and rewrite the later argument: %+v", preview.Changes)
	}

	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote {
		t.Fatalf("apply must succeed: %+v, %v", applied.Blockers, err)
	}
	if got := read(t, root, readme); got != want {
		t.Fatalf("README = %q, want %q", got, want)
	}
	const wantNative = attached +
		"Read `.codex/skills/check/data.txt`.\r\n" +
		"Compare prefix`` skills/check/data.txt\t.codex/skills/check/data.txt ``.\r\n" +
		"Compare prefix`` \"plugins/orbit/skills/check/data.txt\"\t\".codex/skills/check/data.txt\" ``.\r\n"
	native := packageref.RebaseMarkdownReferences([]byte(read(t, root, readme)), markdownSkillRebase("plugins/orbit/skills/check"))
	if string(native) != wantNative {
		t.Fatalf("native Markdown = %q, want %q", native, wantNative)
	}
}

func markdownSkillRebase(source string) packageref.SkillReferences {
	return packageref.SkillReferences{Rebases: []packageref.SkillRebase{{SourceRoot: source, NativeRoot: ".codex/skills/check"}}}
}

func TestMarkdownInlineURLBoundaries(t *testing.T) {
	const plugin = "plugins/orbit/"
	const rule = "rules/context.md"
	const identity = plugin + "skills/check/data.txt"
	const docs = plugin + "skills/check/reference.md"
	const ruleBody = "---\nalwaysApply: true\n---\n# Context\n"
	maxGFMHost := "www." + strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 59)
	type referenceForm struct {
		name, body string
		ignored    bool
	}
	forms := []referenceForm{
		{"ipv6", "https://[2001:db8::1]/`%s`.", true},
		{"ipv6-port", "https://[2001:db8::1]:2222/`%s`.", true},
		{"ipv6-userinfo-zone", "https://sample@[fe80::1%%25en0]:2222/`%s`.", true},
		{"ipvfuture", "https://[v1.ab]/`%s`.", true},
		{"ipvfuture-userinfo-port", "git+ssh://sample@[VFf.alpha:beta!]:2222/`%s`.", true},
		{"escaped-authority", "https://sample%%2Dname@ex%%61mple.test/`%s`.", true},
		{"internationalized-host", "prefix=https://bücher.example/`%s`.", true},
		{"internationalized-host-non-latin", "prefix=https://例え.test/`%s`.", true},
		{"internationalized-host-userinfo-port", "https://mémo@例え.test:2222/`%s`.", true},
		{"punycode-host", "prefix=https://xn--bcher-kva.example/`%s`.", true},
		{"local-file", "file:///srv/archive/`%s`.", true},
		{"colon", "URL:https://example.test/`%s`.", true},
		{"comma", "Mirror,https://example.test/`%s`.", true},
		{"em-dash", "Mirror—https://example.test/`%s`.", true},
		{"emphasis", "prefix=https://example.test/*release*/`%s`.", true},
		{"plain-emphasis", "https://example.test/*release*/`%s`.", true},
		{"strikethrough", "prefix=https://example.test/~~release~~`%s`.", true},
		{"plain-strikethrough", "https://example.test/~~release~~`%s`.", true},
		{"repeated-fragments", "prefix=https://example.test/`" + rule + "`/`%s`?q=1.", true},
		{"plain-repeated-fragments", "https://example.test/`" + rule + "`/`%s`?q=1.", true},
		{"nested-fragment", "prefix=https://example.test/*release/`%s`*.", true},
		{"plain-nested-fragment", "https://example.test/*release/`%s`*.", true},
		{"linkified-prefix", "https://example.test/\\-`%s`.", true},
		{"other-scheme", "prefix=git+ssh://example.test:2222/`%s`.", true},
		{"plain-other-scheme", "git+ssh://sample@example.test:2222/`%s`.", true},
		{"gfm-www", "www.example.test/`%s`.", true},
		{"gfm-www-fragment", "www.example.test/\\-`%s`.", true},
		{"gfm-www-query", "www.example.test/\\-?file=skills/check/data.txt&other=`%s`&last=skills/check/data.txt.", true},
		{"gfm-www-nested-scheme", "www.example.test/?next=https://bad^host/`%s`.", true},
		{"gfm-www-after-rejected-token", "https://bad^host/ www.example.test/\\-?file=skills/check/data.txt&other=`%s`&last=skills/check/data.txt.", true},
		{"gfm-www-unescaped-trigger", "foo_www.example.test/`%s`.", true},
		{"gfm-www-escaped-trigger", "foo\\_www.example.test/`%s`.", false},
		{"gfm-www-scheme-tie", "www.-bad.test://example.test/`%s`.", true},
		{"gfm-www-domain-limit", maxGFMHost + "/`%s`.", true},
		{"gfm-www-overlong-domain", maxGFMHost + "aaaa/`%s`.", false},
		{"gfm-www-rejected-with-scheme", "www.-bad.test/?next=https://example.test/`%s`.", false},
		{"gfm-www-rejected-with-www", "www._www.example.test/`%s`.", false},
		{"gfm-www-query-without-code", "www.example.test/\\-?file=skills/check/data.txt then `%s`.", false},
		{"gfm-email", "www.+check@example.test/\\-`%s`.", false},
		{"formatted-literal", "Literal **://**`%s`.", false},
		{"missing-host", "Literal prefix=https:///`%s`.", false},
		{"plain-missing-host", "Literal https:///`%s`.", false},
		{"invalid-host", "Literal prefix=https://bad^host/`%s`.", false},
		{"invalid-host-www-suffix", "https://bad^host_www.example.test/`%s`.", false},
		{"invalid-host-scheme-suffix", "https://bad^host+git://example.test/`%s`.", false},
		{"invalid-host-code-then-scheme", "https://bad^host/`other`/?next=https://example.test/`%s`.", false},
		{"invalid-host-code-space-then-scheme", "https://bad^host/`part end`/?next=https://example.test/`%s`.", true},
		{"plain-invalid-host", "Literal https://bad^host/`%s`.", false},
		{"quoted-invalid-host", "See the quote.\n\n> Literal https://bad^host/`` %s ``.", false},
		{"cell-invalid-host", "See these values.\n\n| Reference | Value |\n| --- | --- |\n| x | https://bad^host/`%s` |", false},
		{"partially-linkified-invalid-host", "Literal https://bad^host/\\-`%s`.", false},
		{"stray-close-bracket", "Literal https://bad]host/`%s`.", false},
		{"stray-close-bracket-escaped", "Literal https://bad]host/\\-`%s`.", false},
		{"unbracketed-ipv6", "Literal git+ssh://2001:db8::1/`%s`.", false},
		{"invalid-port", "Literal https://[2001:db8::1]:oops/`%s`.", false},
		{"invalid-escaped-authority", "Literal https://sample%%bad@example%%host.test/`%s`.", false},
		{"invalid-ipvfuture", "Literal https://[v1.]/`%s`.", false},
		{"invalid-scoped-ipv6", "Literal https://[fe80::1%%eth0]/`%s`.", false},
		{"invalid-scheme", "Literal prefix=1https://example.test/`%s`.", false},
		{"plain-invalid-scheme", "Literal 1https://example.test/`%s`.", false},
		{"invalid-ip-literal", "Literal https://[not-ip]/`%s`.", false},
		{"unclosed-ip-literal", "Literal https://[2001:db8::1/`%s`.", false},
		{"file-without-path", "Literal file://`%s`.", false},
		{"html-anchor", `See <a href="/landing">https://example.test/</a>` + "`%s`.", false},
		{"html-anchor-uppercase", `See <a href="/landing">prefix=https://example.test/</A>` + "`%s`.", false},
		{"plain-html-anchor-uppercase", `See <a href="/landing">https://example.test/</A>` + "`%s`.", false},
		{"link-parentheses", "[guide](https://example.test/guide)(`%s`).", false},
		{"link-em-dash", "[https://example.test/](assets/guide.md)—`%s`.", false},
		{"link-label", "prefix=https://example.test/[`%s`](assets/guide.md).", false},
		{"plain-link-label", "https://example.test/[`%s`](assets/guide.md).", false},
		{"image-parentheses", "![https://example.test/](assets/guide.png)(`%s`).", false},
		{"image-em-dash", "![guide](https://example.test/guide.png)—`%s`.", false},
		{"angle-autolink", "<https://example.test/>`%s`.", false},
		{"whitespace", "prefix=https://example.test/*release*/ `%s`.", false},
		{"plain-whitespace", "https://example.test/*release*/ `%s`.", false},
		{"table-cell", "See these values.\n\n| URL | Path |\n| --- | --- |\n|prefix=https://example.test/|`%s`|", false},
		{"plain-table-cell", "See these values.\n\n| URL | Path |\n| --- | --- |\n|https://example.test/|`%s`|", false},
		{"whitespace-in-fragment", "prefix=https://example.test/`part end`/`%s`.", false},
		{"plain-whitespace-in-fragment", "https://example.test/`part end`/`%s`.", false},
		{"www-whitespace-in-fragment", "www.example.test/`part end`/`%s`.", false},
		{"quoted-whitespace-in-fragment", "See the quote.\n\n> https://example.test/``part\n> end``/`%s`.", false},
		{"url-in-independent-code", "`https://example.test/`/`%s`.", false},
	}
	for i := range forms {
		forms[i].body = "Résumé: " + forms[i].body
	}
	forms = append(forms,
		referenceForm{"rejected-url-underscore-email", "Read https://bad^host/_abc/`%s`..@example.test.", false},
		referenceForm{"rejected-url-paren-email", "Résumé: https://bad^host/(name`%s`@example.test).", false},
		referenceForm{"valid-url-underscore-email", "Read https://good.example/_abc/`%s`..@example.test.", true},
		referenceForm{"valid-url-paren-email", "Résumé: https://good.example/(name`%s`@example.test).", true},
		referenceForm{"rejected-url-escaped-delimiters", "Read https://bad^host/_abc/\\`%s\\`..@example.test.", true},
		referenceForm{"rejected-url-unmatched-delimiter", "Résumé: https://bad^host/(name`%s@example.test).", true},
		referenceForm{"ordinary-bare-email", "Read reviewer.team+check@example.test and `%s`.", false},
		referenceForm{"angle-email", "Read <docs@example.test> and `%s`.", false},
	)
	for _, form := range forms {
		for _, ending := range []struct{ name, bytes string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
			for _, mapping := range []struct{ name, path, problem string }{
				{"unique", rule, ""},
				{"identity", identity, ""},
				{"missing", ".tessl/plugins/upstream/orbit/rules/missing.md", "is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"},
				{"ambiguous", plugin + rule, "has multiple declared file destinations; choose the intended path and migrate the file manually"},
			} {
				t.Run(form.name+"/"+ending.name+"/"+mapping.name, func(t *testing.T) {
					root, opts := fixture(t)
					put(t, root, plugin+".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/inspect","skills/check"],"rules":{"first":{"rules":"rules/context.md"},"second":{"rules":"plugins/orbit/rules/context.md"}}}`, 0o644)
					put(t, root, plugin+rule, ruleBody, 0o644)
					put(t, root, plugin+plugin+rule, ruleBody, 0o644)
					put(t, root, plugin+"skills/check/earlier.md", "Read `"+rule+"`."+ending.bytes, 0o640)
					body := strings.ReplaceAll(form.body, "\n", ending.bytes) + ending.bytes
					input := fmt.Sprintf(body, mapping.path)
					put(t, root, docs, input, 0o640)
					before := treeAt(t, root)
					opts.DryRun = true
					preview, err := Convert(opts)
					if preview.Wrote || !matches(before, treeAt(t, root)) {
						t.Fatal("preview wrote to the fixture")
					}
					absent(t, root, ReceiptPath)
					absent(t, root, transactionPath)
					opts.DryRun = false
					if !form.ignored && mapping.problem != "" {
						want := []Blocker{{Path: docs, Reason: "owned reference " + mapping.problem}}
						var refusal *Error
						if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || !reflect.DeepEqual(blockerReasons(preview.Blockers), want) || len(preview.Blockers[0].Lines) != 1 {
							t.Fatalf("preview did not return the exact blocker: %+v, %v", preview.Blockers, err)
						}
						applied, err := Convert(opts)
						if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || !reflect.DeepEqual(blockerReasons(applied.Blockers), want) || len(applied.Blockers[0].Lines) != 1 {
							t.Fatalf("apply did not return the exact blocker: %+v, %v", applied.Blockers, err)
						}
						if applied.Wrote || !matches(before, treeAt(t, root)) {
							t.Fatal("apply wrote despite the blocker")
						}
						absent(t, root, ReceiptPath)
						absent(t, root, transactionPath)
						return
					}
					if err != nil {
						t.Fatalf("preview must succeed: %+v, %v", preview.Blockers, err)
					}
					want := input
					moved := !form.ignored && mapping.path == rule
					if moved {
						want = fmt.Sprintf(body, plugin+rule)
					}
					i := slices.IndexFunc(preview.Changes, func(c Change) bool { return c.Path == docs })
					if !moved && i != -1 {
						t.Fatal("preview proposed changing a byte-identical document")
					}
					if moved && (i == -1 || preview.Changes[i].Before != input || preview.Changes[i].After != want ||
						preview.Changes[i].BeforeMode != 0o640 || preview.Changes[i].AfterMode != 0o640) {
						t.Fatal("preview did not rewrite only the declared path")
					}
					applied, err := Convert(opts)
					if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
						t.Fatalf("apply did not match preview: %+v, %v", applied.Blockers, err)
					}
					after := treeAt(t, root)[docs]
					if string(after.Content) != want || after.Mode != 0o640 {
						t.Fatalf("apply did not preserve surrounding bytes and mode: %q, %o", after.Content, after.Mode)
					}
					if mapping.name == "identity" {
						wantNative := input
						if !form.ignored {
							wantNative = fmt.Sprintf(body, ".codex/skills/check/data.txt")
						}
						native := packageref.RebaseMarkdownReferences(after.Content, markdownSkillRebase(plugin+"skills/check"))
						if string(native) != wantNative {
							t.Fatalf("native Markdown = %q, want %q", native, wantNative)
						}
					}
					absent(t, root, transactionPath)
				})
			}
		}
	}
}

func TestDeclaredMarkdownPathsAfterInstructionEdit(t *testing.T) {
	root := t.TempDir()
	put(t, root, ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check"]}`, 0o644)
	put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
	const name = "skills/check/reference.md"
	const input = "Run `tessl plugin lint` from the root of the checkout containing this file.\r\n\r\n" +
		"Résumé: `.tessl/plugins/upstream/orbit/skills/check/SKILL.md` here.\r\n"
	const want = "Run `acr validate .` from the root of the checkout containing this file.\r\n\r\n" +
		"Résumé: `skills/check/SKILL.md` here.\r\n"
	put(t, root, name, input, 0o640)
	before := treeAt(t, root)
	opts := Options{PackageRoot: root, Repository: "https://github.com/destination/nebula", DryRun: true}
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || !matches(before, treeAt(t, root)) {
		t.Fatalf("preview must succeed without writes: %+v, %v", preview.Blockers, err)
	}
	if !slices.ContainsFunc(preview.Changes, func(c Change) bool {
		return c.Path == name && c.Before == input && c.After == want && c.BeforeMode == 0o640 && c.AfterMode == 0o640
	}) {
		t.Fatal("preview did not translate both edits at their correct offsets")
	}
	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) || read(t, root, name) != want {
		t.Fatalf("apply did not match preview: %+v, %v", applied.Blockers, err)
	}
}

func TestDeclaredMarkdownPathsRefuseBeforeWrites(t *testing.T) {
	const plugin = "plugins/orbit/"
	const rule = "rules/context.md"
	const pipeRule = "rules/a|b.md"
	const ruleBody = "---\nalwaysApply: true\n---\n# Context\n"
	const docs = plugin + "skills/check/reference.md"
	const missing = ".tessl/plugins/upstream/orbit/rules/missing.md"
	const ambiguous = ` has multiple declared file destinations; choose the intended path and migrate the file manually`
	const incomplete = ` is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration`
	const compound = ` does not occupy the entire Markdown code span; migrate the compound reference manually`
	for _, tc := range []struct {
		name, body, reference, problem, collidingRule string
	}{
		{"ambiguous", "Read `" + plugin + rule + "`.\n", plugin + rule, ambiguous, rule},
		{"ambiguous-after-link", "[site](https://example.test/)—`" + plugin + rule + "`.\n", plugin + rule, ambiguous, rule},
		{"ambiguous-after-autolink", "<https://example.test/>—`" + plugin + rule + "`.\n", plugin + rule, ambiguous, rule},
		{"ambiguous-lf", "Read `` " + plugin + rule + "\n``.\n", plugin + rule, ambiguous, rule},
		{"ambiguous-crlf", "Read ``\r\n" + plugin + rule + " ``.\r\n", plugin + rule, ambiguous, rule},
		{"ambiguous-table", "| Name |\n| --- |\n| `" + plugin + "rules/a\\|b.md` |\n", plugin + pipeRule, ambiguous, pipeRule},
		{"missing", "Read `" + missing + "`.\n", missing, incomplete, ""},
		{"missing-space", "Read `` skills/check/missing file.txt ``.\r\n", "skills/check/missing file.txt", incomplete, ""},
		{"missing-folded-space", "Read ``skills/check/missing\r\nfile.txt``.\r\n", "skills/check/missing file.txt", incomplete, ""},
		{"missing-command-operand", "Read `cat skills/check/missing file.txt`.\n", "skills/check/missing", incomplete, ""},
		{"missing-fragment-path", "[Data](skills/check/data.txt.bak#entry).\n", "skills/check/data.txt.bak#entry", incomplete, ""},
		{"missing-after-url-space", "See prefix=https://example.test/*release*/ `" + missing + "`.\n", missing, incomplete, ""},
		{"missing-after-url-table-cell", "| URL | Path |\n| --- | --- |\n|prefix=https://example.test/|`" + missing + "`|\n", missing, incomplete, ""},
		{"missing-lf", "Read ``\n" + missing + " ``.\n", missing, incomplete, ""},
		{"missing-crlf", "Read `` " + missing + "\r\n``.\r\n", missing, incomplete, ""},
		{"quoted-command", "> Read `cat skills/check/check.sh`.\n", "skills/check/check.sh", compound, ""},
		{"command-with-identity", "Read `cat " + plugin + "skills/check/data.txt skills/check/data.txt`.\n", "skills/check/data.txt", compound, ""},
		{"suffix", "Read `" + rule + "#entry`.\n", rule + "#entry", compound, ""},
		{"identity-with-suffix", "Read `" + plugin + "skills/check/data.txt#entry`.\n", plugin + "skills/check/data.txt#entry", compound, ""},
		{"fenced", "```text\n`" + rule + "`\n```\n", rule + "`", incomplete, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			rules := `["rules/context.md"]`
			put(t, root, plugin+rule, ruleBody, 0o644)
			if tc.collidingRule != "" {
				rules = fmt.Sprintf(`{"first":{"rules":%q},"second":{"rules":%q}`, tc.collidingRule, plugin+tc.collidingRule)
				if tc.collidingRule != rule {
					rules += `,"outer":{"rules":"rules/context.md"}`
					put(t, root, plugin+tc.collidingRule, ruleBody, 0o644)
				}
				rules += "}"
				put(t, root, plugin+plugin+tc.collidingRule, ruleBody, 0o644)
			}
			put(t, root, plugin+".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/inspect","skills/check"],"rules":`+rules+`}`, 0o644)
			put(t, root, plugin+"skills/check/earlier.md", "Read `"+rule+"`.\n", 0o640)
			put(t, root, docs, tc.body, 0o644)
			before := treeAt(t, root)
			want := []Blocker{{Path: docs, Reason: "owned reference" + tc.problem}}
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || !reflect.DeepEqual(blockerReasons(report.Blockers), want) || len(report.Blockers[0].Lines) != 1 {
					t.Fatalf("dry=%t: expected exact path refusal, got %+v, %v", dry, report.Blockers, err)
				}
				if strings.Contains(FormatText(report), tc.reference) {
					t.Fatal("diagnostic exposed the source reference")
				}
				if report.Wrote || !matches(before, treeAt(t, root)) {
					t.Fatalf("dry=%t: refusal wrote state", dry)
				}
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
			}
		})
	}
}

func TestDeclaredMarkdownPathsEncodeNewPrefix(t *testing.T) {
	const rule = "rules/context.md"
	const installed = ".tessl/plugins/upstream/orbit/"
	const table = "| Name |\n| --- |\n"
	for _, tc := range []struct {
		name, selected, before, after string
	}{
		{"escape inserted table pipe", "plugins/or|bit", table + "| `" + installed + rule + "` |\n", table + "| `plugins/or\\|bit/" + rule + "` |\n"},
		{"keep unequal backtick run", "plugins/or`bit", "Read ``" + rule + "``.\n", "Read ``plugins/or`bit/" + rule + "``.\n"},
		{"refuse matching backtick run", "plugins/or`bit", "Read `" + rule + "`.\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			put(t, root, tc.selected+"/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","rules":["rules/context.md"],"skills":["skills/check"]}`, 0o644)
			put(t, root, tc.selected+"/"+rule, "---\nalwaysApply: true\n---\n# Context\n", 0o644)
			put(t, root, tc.selected+"/skills/check/SKILL.md", "Read ``"+rule+"``.\n", 0o644)
			name := tc.selected + "/skills/check/reference.md"
			put(t, root, name, tc.before, 0o640)
			before := treeAt(t, root)
			opts := Options{PackageRoot: filepath.Join(root, filepath.FromSlash(tc.selected)), Repository: "https://github.com/destination/nebula", DryRun: true}
			preview, previewErr := Convert(opts)
			if preview.Wrote || !matches(before, treeAt(t, root)) {
				t.Fatal("preview wrote state")
			}
			opts.DryRun = false
			applied, applyErr := Convert(opts)
			absent(t, root, transactionPath)
			if tc.after == "" {
				want := []Blocker{{Path: name, Reason: "owned reference cannot be represented with the existing Markdown code delimiters and padding; migrate the file manually"}}
				for _, result := range []struct {
					report Report
					err    error
				}{{preview, previewErr}, {applied, applyErr}} {
					var refusal *Error
					if !errors.As(result.err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || !reflect.DeepEqual(blockerReasons(result.report.Blockers), want) || len(result.report.Blockers[0].Lines) != 1 {
						t.Fatalf("expected Markdown delimiter refusal, got %+v, %v", result.report.Blockers, result.err)
					}
				}
				if applied.Wrote || !matches(before, treeAt(t, root)) {
					t.Fatal("refusal wrote state")
				}
				absent(t, root, ReceiptPath)
				return
			}
			if previewErr != nil || applyErr != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
				t.Fatalf("preview and apply must agree: %+v, %v / %+v, %v", preview.Blockers, previewErr, applied.Blockers, applyErr)
			}
			if file := treeAt(t, root)[name]; string(file.Content) != tc.after || file.Mode != 0o640 {
				t.Fatalf("applied bytes or mode differ: %q, %o", file.Content, file.Mode)
			}
		})
	}
}

func TestDeterministicConvertOmitsSemanticInventory(t *testing.T) {
	root, opts := fixture(t)
	body := "def test_install():\n    tessl install upstream/orbit\n"
	put(t, root, "tests/test_orbit.py", body, 0o644)
	report, err := Convert(opts)
	if err != nil {
		t.Fatalf("tests/ leaked into deterministic inventory: %v", err)
	}
	if !report.Wrote {
		t.Fatal("clean conversion did not apply")
	}
	if read(t, root, "tests/test_orbit.py") != body {
		t.Fatal("tests/ classified or rewritten")
	}
	for _, c := range report.Changes {
		if strings.HasPrefix(c.Path, "tests/") || strings.HasSuffix(c.Path, ".acr-package.json") {
			t.Fatalf("deterministic conversion leaked semantic inventory: %s", c.Path)
		}
	}
	absent(t, root, "plugins/orbit/skills/inspect/.acr-package.json")
	absent(t, root, "plugins/orbit/skills/check/.acr-package.json")
}

func TestSchema4ReceiptRoundTripWithoutInput(t *testing.T) {
	root, opts := fixture(t)
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote {
		t.Fatalf("initial conversion: %+v, %v", applied, err)
	}
	data := read(t, root, ReceiptPath)
	var rec receiptV4
	if err := json.Unmarshal([]byte(data), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.SchemaVersion != 4 || rec.SourcePackage != "upstream/orbit" || rec.Package != "destination/nebula" || rec.Version != "2.3.4" || strings.Contains(data, `"conversionInputSha256"`) {
		t.Fatalf("unbound schema-4 receipt: %+v", rec)
	}
	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err != nil || string(encoded)+"\n" != data {
		t.Fatalf("schema-4 round trip differs: %v", err)
	}
	before := treeAt(t, root)
	for _, dry := range []bool{false, true} {
		opts.DryRun = dry
		report, err := Convert(opts)
		if err != nil || !report.Current || report.Wrote || len(report.Changes) != 0 || len(report.Notes) != 0 || report.Package != applied.Package || !reflect.DeepEqual(report.Artifacts, applied.Artifacts) || !reflect.DeepEqual(report.PublishedFiles, applied.PublishedFiles) {
			t.Fatalf("dry=%t: schema-4 rerun: %+v, %v", dry, report, err)
		}
		assertReceiptUnchanged(t, root, before, data, 0o600)
	}
}

func TestParentReceiptWithExcludedFiles(t *testing.T) {
	const env = ".env"
	const sample = ".env.samples/appearance.txt"
	const drift = "converted output was edited, added or removed; restore it before rerunning this migration"
	// Frozen schema-3 output from parent 62e738356c1c8faf7a49b7ef978064168dfe5cd2
	// for this synthetic producer, independent of today's snapshot code.
	data, err := os.ReadFile("testdata/receipt-v3-parent.json")
	if err != nil {
		t.Fatal(err)
	}
	historical := string(data)
	for _, name := range []string{"upgrade-and-replay", "changed-bytes", "missing-file", "executable-bit", "changed-before-rename"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			opts := Options{PackageRoot: root, Repository: "https://github.com/destination/nebula"}
			put(t, root, ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit colors","skills":["skills/colors"]}`+"\n", 0o644)
			put(t, root, "skills/colors/SKILL.md", "---\nname: colors\ndescription: List sample colors.\n---\n# Colors\nList blue and green.\n", 0o644)
			put(t, root, env, "SAMPLE_COLOR=blue\n", 0o644)
			put(t, root, sample, "green\n", 0o644)
			if report, err := Convert(opts); err != nil || !report.Wrote {
				t.Fatalf("fresh conversion: %+v, %v", report, err)
			}
			fresh := read(t, root, ReceiptPath)
			if strings.Contains(fresh, env) || strings.Contains(fresh, "SAMPLE_COLOR") {
				t.Fatal("fresh receipt recorded an excluded file")
			}
			put(t, root, ReceiptPath, historical, 0o640)
			put(t, root, ".env.local", "SAMPLE_COLOR=yellow\n", 0o600)
			put(t, root, ".env.samples/unrecorded.txt", "orange\n", 0o600)

			switch name {
			case "upgrade-and-replay":
				assertLegacyReceiptUpgrade(t, root, opts, 3, historical, upgradeOracle(historical), 0o640, 0o640)
				// The upgraded receipt must still check the preserved evidence.
				put(t, root, env, "SAMPLE_COLOR=red\n", 0o644)
				assertLegacyReceiptRefuses(t, root, opts, drift, 0o640)
			case "changed-bytes":
				put(t, root, env, "SAMPLE_COLOR=red\n", 0o644)
				assertLegacyReceiptRefuses(t, root, opts, drift, 0o640)
			case "missing-file":
				if err := os.Remove(filepath.Join(root, sample)); err != nil {
					t.Fatal(err)
				}
				assertLegacyReceiptRefuses(t, root, opts, drift, 0o640)
			case "executable-bit":
				if err := os.Chmod(filepath.Join(root, env), 0o755); err != nil {
					t.Fatal(err)
				}
				assertLegacyReceiptRefuses(t, root, opts, drift, 0o640)
			case "changed-before-rename":
				plan, err := Prepare(opts)
				if err != nil {
					t.Fatal(err)
				}
				var changed tree
				report, err := plan.apply(transactionHooks{Before: func(phase, _ string) error {
					if phase == "write" {
						put(t, root, sample, "yellow\n", 0o644)
						changed = treeAt(t, root)
					}
					return nil
				}})
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "source_changed" || report.Current || report.Wrote || len(report.Changes) != 0 || len(report.Notes) != 0 {
					t.Fatalf("apply after drift: %+v, %v", report, err)
				}
				assertReceiptUnchanged(t, root, changed, historical, 0o640)
			}
		})
	}
}

func TestParentReceiptWithExcludedSelection(t *testing.T) {
	const sourceMetadata = ".tessl-plugin/plugin.json"
	const sourcePlugin = `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit colors","skills":["skills/colors"]}` + "\n"
	const skill = "skills/colors/SKILL.md"
	for _, tc := range []struct{ name, fixture, selected string }{
		{"sample", "sample", "modules/.env.samples"},
		{"grok", "grok", ".grok"},
		{"mixed case", "grok", ".VSCODE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Frozen receipts written by 62e738356c1c8faf7a49b7ef978064168dfe5cd2
			// for these inert producer fixtures, not by the code under test.
			data, err := os.ReadFile("testdata/receipt-v3-selected-" + tc.fixture + ".json")
			if err != nil {
				t.Fatal(err)
			}
			historical := string(data)
			if tc.selected == ".VSCODE" {
				// The mixed-case fixture changes only the selected path and the
				// independently hashed YAML containing that path.
				historical = strings.ReplaceAll(historical, ".grok", tc.selected)
				historical = strings.Replace(historical,
					"fb2edf0f272d035a7246ab6ca7125c0f83f076c82a5efcb4d0d3d2bc97370e49",
					"7f60582b2a22f2c7b116deab32be0354aa4e6d785f242dcbd3ca78ddf1f85424", 1)
			}
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			selected := filepath.Join(root, tc.selected)
			opts := Options{PackageRoot: selected, Repository: "https://github.com/destination/nebula"}
			put(t, selected, sourceMetadata, sourcePlugin, 0o644)
			put(t, selected, skill, "---\nname: colors\ndescription: List sample colors.\n---\n# Colors\nList blue and green.\n", 0o644)
			before := treeAt(t, root)
			beforeSelected := treeAt(t, selected)
			for _, pkg := range []string{selected, filepath.Join(selected, "skills/colors")} {
				for _, dry := range []bool{true, false} {
					fresh := opts
					fresh.PackageRoot, fresh.DryRun = pkg, dry
					report, err := Convert(fresh)
					var refusal *Error
					if !errors.As(err, &refusal) || refusal.Code != "unsafe_path" || report.Current || report.Wrote || len(report.Changes) != 0 || !reflect.DeepEqual(before, treeAt(t, root)) || !reflect.DeepEqual(beforeSelected, treeAt(t, selected)) {
						t.Fatalf("fresh selection %s dry=%t: %+v, %v", pkg, dry, report, err)
					}
					absent(t, root, ReceiptPath)
					absent(t, root, transactionPath)
				}
			}
			if err := os.Remove(filepath.Join(selected, sourceMetadata)); err != nil {
				t.Fatal(err)
			}
			put(t, root, manifest.Filename, `# Original name: "upstream/orbit"
schemaVersion: 1
name: destination/nebula
version: 2.3.4
description: Orbit colors
source:
    repository: https://github.com/destination/nebula
artifacts:
    skills:
        - id: colors
          path: `+tc.selected+"/skills/colors\n", 0o644)
			put(t, selected, "unrecorded.txt", "orange\n", 0o600)
			put(t, root, ReceiptPath, strings.Replace(historical, tc.selected+"/"+sourceMetadata, sourceMetadata, 1), 0o640)
			assertLegacyReceiptRefuses(t, root, opts, "receipt does not record a historical conversion of the selected producer; restore the original receipt and source selection", 0o640)
			put(t, root, ReceiptPath, historical, 0o640)
			different := opts
			different.PackageRoot = root
			assertLegacyReceiptRefuses(t, root, different, "receipt conversion options or required fields differ; restore the original source for a different migration", 0o640)
			beforeSelected = treeAt(t, selected)
			if tc.selected == ".grok" {
				// A restored but unreadable manifest must not enter the snapshot.
				before = treeAt(t, root)
				plan, err := Prepare(opts)
				if err != nil || !plan.Report.Current || len(plan.Report.Changes) != 1 {
					t.Fatalf("prepare upgrade: %+v, %v", plan.Report, err)
				}
				report, err := plan.apply(transactionHooks{Before: func(phase, _ string) error {
					if phase == "write" {
						put(t, selected, sourceMetadata, sourcePlugin, 0)
					}
					return nil
				}})
				assertRestoredManifestRefusal(t, report, err, tc.selected+"/"+sourceMetadata)
				assertReceiptUnchanged(t, root, before, historical, 0o640)
				assertReplayRefusesRestoredManifest(t, root, opts, tc.selected+"/"+sourceMetadata, historical)
			}
			upgraded := upgradeOracle(historical)
			assertLegacyReceiptUpgrade(t, root, opts, 3, historical, upgraded, 0o640, 0o640)
			if !reflect.DeepEqual(beforeSelected, treeAt(t, selected)) {
				t.Fatal("receipt upgrade changed the selected producer")
			}
			if tc.selected == ".grok" {
				// A dangling manifest entry still counts as output drift.
				if err := os.Symlink("missing-inert-fixture", filepath.Join(selected, sourceMetadata)); err != nil {
					t.Fatal(err)
				}
				assertReplayRefusesRestoredManifest(t, root, opts, tc.selected+"/"+sourceMetadata, upgraded)
			}
			put(t, selected, skill, "different colors\n", 0o644)
			assertLegacyReceiptRefuses(t, root, opts, "converted output was edited, added or removed; restore it before rerunning this migration", 0o640)
		})
	}
}

func TestParentReceiptCannotOpenHistoricallyExcludedSelection(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{".git", ".vscode"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const receiptBytes = "inert malformed test receipt\n"
	put(t, root, ReceiptPath, receiptBytes, 0o640)
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		report, err := Convert(Options{PackageRoot: filepath.Join(root, ".vscode"), Repository: "https://github.com/destination/nebula", DryRun: dry})
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "unsafe_path" || refusal.Path != ".vscode" || report.Current || report.Wrote || len(report.Changes) != 0 {
			t.Fatalf("dry=%t: historically excluded selection: %+v, %v", dry, report, err)
		}
		assertReceiptUnchanged(t, root, before, receiptBytes, 0o640)
	}
}

func assertReplayRefusesRestoredManifest(t *testing.T, root string, opts Options, name, receiptBytes string) {
	t.Helper()
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		assertRestoredManifestRefusal(t, report, err, name)
		assertReceiptUnchanged(t, root, before, receiptBytes, 0o640)
	}
	if err := os.Remove(filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
}

func assertRestoredManifestRefusal(t *testing.T, report Report, err error, name string) {
	t.Helper()
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "receipt_conflict" || refusal.Path != name || !strings.Contains(refusal.Reason, "retired producer manifest reappeared") || report.Current || report.Wrote || len(report.Changes) != 0 || len(report.Notes) != 0 {
		t.Fatalf("restored manifest %s: report=%+v error=%v", name, report, err)
	}
}

func TestSchema2ReceiptCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, options, fields string
		removedAgentPath      bool
	}{
		// f9e92b73 serialized acceptAgentWidening:false even for purely
		// deterministic conversions, while omitting agent and policyChanges.
		{"base-deterministic", `"acceptAgentWidening": false,`, "", false},
		{"empty-legacy-fields", `"agent": "", "acceptAgentWidening": false,`, `"agentRuns": [], "policyChanges": [],`, false},
		{"null-legacy-lists", `"agent": "", "acceptAgentWidening": false,`, `"agentRuns": null, "policyChanges": null,`, false},
		{"agent-selection", `"agent": "codex",`, "", true},
		{"accepted-widening", `"acceptAgentWidening": true,`, "", true},
		{"agent-run", "", `"agentRuns": [{"agent":"codex","path":"skills/check"}],`, true},
		{"policy-change", "", `"policyChanges": [{"path":"review.yml","from":"score","to":"review"}],`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts, historical := schema3ReceiptFixture(t)
			data := strings.Replace(historical, `"options": {`, `"options": {`+tc.options, 1)
			data = strings.Replace(data, `"schemaVersion": 3,`, `"schemaVersion": 2,`+tc.fields, 1)
			mode := os.FileMode(0o600)
			if tc.name == "empty-legacy-fields" {
				mode = 0o644 // Git checkout mode must survive the upgrade.
			} else if tc.name == "null-legacy-lists" {
				mode = 0o440
			}
			if !tc.removedAgentPath {
				assertLegacyReceiptUpgrade(t, root, opts, 2, data, upgradeOracle(historical), mode, uint32(mode))
				return
			}
			put(t, root, ReceiptPath, data, mode)
			assertLegacyReceiptRefuses(t, root, opts, "receipt came from the removed agent path; restart from the original source checkout and migrate the remaining files manually before rerunning deterministic conversion", mode)
		})
	}
}

func TestLegacyReceiptModePreservation(t *testing.T) {
	for _, version := range []int{2, 3} {
		for _, tc := range []struct {
			name  string
			mode  os.FileMode
			posix uint32
		}{
			{"readonly", 0o440, 0o440},
			{"sticky", os.ModeSticky | 0o640, 0o1640},
			{"setuid", os.ModeSetuid | 0o640, 0o4640},
			{"setgid", os.ModeSetgid | 0o640, 0o2640},
		} {
			t.Run(fmt.Sprintf("schema-%d/%s", version, tc.name), func(t *testing.T) {
				root, opts, original, upgraded := legacyReceiptFixture(t, version)
				if tc.mode&os.ModeSetgid != 0 {
					// Darwin can inherit a temp-directory group the test user is not in.
					for _, name := range []string{root, filepath.Join(root, ReceiptPath)} {
						if err := os.Chown(name, -1, os.Getegid()); err != nil {
							t.Fatal(err)
						}
					}
				}
				assertLegacyReceiptUpgrade(t, root, opts, version, original, upgraded, tc.mode, tc.posix)
			})
		}
	}
}

func TestLegacyReceiptGroupMismatch(t *testing.T) {
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	group := slices.IndexFunc(groups, func(gid int) bool { return gid != os.Getegid() })
	if group < 0 {
		t.Skip("requires a second group to create a mismatched receipt as the current user")
	}
	for _, version := range []int{2, 3} {
		for _, tc := range []struct {
			name string
			mode os.FileMode
			ok   bool
		}{
			{"setgid", os.ModeSetgid | 0o600, false},
			{"setuid-group-write", os.ModeSetuid | 0o660, false},
			{"group-write", 0o660, false},
			{"owner-only", 0o600, true},
		} {
			t.Run(fmt.Sprintf("schema-%d/%s", version, tc.name), func(t *testing.T) {
				root, opts, original, upgraded := legacyReceiptFixture(t, version)
				name := filepath.Join(root, ReceiptPath)
				if err := os.Chown(root, -1, groups[group]); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(root, os.ModeSetgid|0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chown(name, -1, os.Getegid()); err != nil {
					t.Fatal(err)
				}
				put(t, root, ReceiptPath, original, tc.mode)
				before := treeAt(t, root)
				originalInfo, err := os.Lstat(name)
				if err != nil {
					t.Fatal(err)
				}
				identity := originalInfo.Sys().(*syscall.Stat_t)
				if int(identity.Uid) != os.Geteuid() || int(identity.Gid) != os.Getegid() {
					t.Fatal("fixture did not establish the same owner and a different group from staging")
				}
				if tc.ok {
					assertLegacyReceiptUpgrade(t, root, opts, version, original, upgraded, tc.mode, 0o600)
				} else {
					report, err := Convert(opts)
					var refusal *Error
					if !errors.As(err, &refusal) || refusal.Code != "unsupported_file_mode" || refusal.Path != ReceiptPath ||
						report.Current || report.Wrote || report.Changes == nil || len(report.Changes) != 0 || report.Notes == nil || len(report.Notes) != 0 {
						t.Fatalf("group mismatch: current=%v wrote=%v changes=%d notes=%v error=%v", report.Current, report.Wrote, len(report.Changes), report.Notes, err)
					}
					assertReceiptUnchanged(t, root, before, original, tc.mode)
				}
				info, err := os.Lstat(name)
				if err != nil {
					t.Fatal(err)
				}
				wantGID := identity.Gid
				if tc.ok {
					wantGID = uint32(groups[group])
				}
				after := info.Sys().(*syscall.Stat_t)
				if after.Uid != identity.Uid || after.Gid != wantGID || os.SameFile(originalInfo, info) == tc.ok {
					t.Fatalf("receipt uid=%d gid=%d same inode=%t, want uid=%d gid=%d same inode=%t", after.Uid, after.Gid, os.SameFile(originalInfo, info), identity.Uid, wantGID, !tc.ok)
				}
			})
		}
	}
}

func assertLegacyReceiptUpgrade(t *testing.T, root string, opts Options, from int, original, upgraded string, mode os.FileMode, posixMode uint32) {
	t.Helper()
	put(t, root, ReceiptPath, original, mode)
	before := treeAt(t, root)
	assertReceiptUnchanged(t, root, before, original, mode)
	var preview []Change
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		if err != nil || !report.Current || report.Wrote == dry || report.DryRun != dry || report.ReportVersion != 1 || len(report.Changes) != 1 {
			t.Fatalf("dry=%t: legacy deterministic rerun: %+v, %v", dry, report, err)
		}
		verb, action, wantBytes := "Upgraded", "Updated receipt for", upgraded
		if dry {
			verb, action, wantBytes = "Would upgrade", "Would update receipt for", original
			preview = report.Changes
		} else if !reflect.DeepEqual(preview, report.Changes) {
			t.Fatal("applied change differs from preview")
		}
		if !slices.Equal(report.Notes, []string{fmt.Sprintf("%s .acr-producer-migration.json from schema %d to 4.", verb, from)}) {
			t.Fatalf("upgrade note: %v", report.Notes)
		}
		change := report.Changes[0]
		if change.Path != ReceiptPath || change.Operation != "modify" || change.Before != original || change.After != upgraded || change.BeforeMode != posixMode || change.AfterMode != posixMode || !strings.HasPrefix(change.Diff, "--- a/"+ReceiptPath+"\n+++ b/"+ReceiptPath+"\n") {
			t.Fatalf("unexpected receipt change: %+v", change)
		}
		if text := FormatText(report); !strings.HasPrefix(text, action+" upstream/orbit 2.3.4 → destination/nebula 2.3.4\n") || !strings.Contains(text, fmt.Sprintf("modify %s (mode %04o → %04o)\n", ReceiptPath, posixMode, posixMode)) {
			t.Fatalf("unexpected text report: %s", text)
		}
		assertReceiptUnchanged(t, root, before, wantBytes, mode)
	}
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		if err != nil || !report.Current || report.Wrote || report.DryRun != dry || len(report.Changes) != 0 || len(report.Notes) != 0 || !strings.HasPrefix(FormatText(report), "Already current upstream/orbit 2.3.4 → destination/nebula 2.3.4\n") {
			t.Fatalf("dry=%t: upgraded rerun: %+v, %v", dry, report, err)
		}
		assertReceiptUnchanged(t, root, before, upgraded, mode)
	}
}

func assertLegacyReceiptRefuses(t *testing.T, root string, opts Options, reason string, mode os.FileMode) {
	t.Helper()
	before, data := treeAt(t, root), read(t, root, ReceiptPath)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "receipt_conflict" || refusal.Path != ReceiptPath || refusal.Reason != reason || report.Current || report.Wrote || len(report.Changes) != 0 || len(report.Notes) != 0 {
			t.Fatalf("dry=%t: report=%+v error=%v", dry, report, err)
		}
		assertReceiptUnchanged(t, root, before, data, mode)
	}
}

// testdata/receipt-v3.json is the v0.6.0 writer's output for fixture.
// Use it as the byte oracle, independently of today's writer. The dedicated
// publisher pin changed since v0.6.0, so restore its exact historical bytes
// here rather than regenerating or modifying any receipt evidence.
func schema3ReceiptFixture(t *testing.T) (string, Options, string) {
	t.Helper()
	root, opts := fixture(t)
	if _, err := Convert(opts); err != nil {
		t.Fatal(err)
	}
	publisher, err := os.ReadFile("testdata/publisher-v0.6.0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, publishWorkflowPath, string(publisher), 0o644)
	historical, err := os.ReadFile("testdata/receipt-v3.json")
	if err != nil {
		t.Fatal(err)
	}
	return root, opts, string(historical)
}

func upgradeOracle(historical string) string {
	// Only the version changes from the frozen v0.6.0 bytes. In particular, the
	// reviewed-input digest is absent and the historical source isn't rebuilt.
	return strings.Replace(historical, `"schemaVersion": 3,`, `"schemaVersion": 4,`, 1)
}

func legacyReceiptFixture(t *testing.T, version int) (root string, opts Options, legacy, upgraded string) {
	t.Helper()
	root, opts, legacy = schema3ReceiptFixture(t)
	upgraded = upgradeOracle(legacy)
	if version == 2 {
		legacy = strings.Replace(legacy, `"schemaVersion": 3,`, `"schemaVersion": 2,`, 1)
		legacy = strings.Replace(legacy, `"options": {`, `"options": {"acceptAgentWidening": false,`, 1)
	}
	put(t, root, ReceiptPath, legacy, 0o644)
	return
}

func assertReceiptUnchanged(t *testing.T, root string, before tree, receiptBytes string, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(filepath.Join(root, ReceiptPath))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != mode || read(t, root, ReceiptPath) != receiptBytes || !reflect.DeepEqual(before, treeAt(t, root)) {
		t.Fatalf("receipt mode %v (want %v), bytes or converted output differ", info.Mode(), mode)
	}
	absent(t, root, transactionPath)
}

func TestLegacyReceiptPrepareApply(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			root, opts, legacy, upgraded := legacyReceiptFixture(t, version)
			before := treeAt(t, root)
			opts.DryRun = true
			plan, err := Prepare(opts)
			if err != nil || !plan.Report.Current || plan.Report.Wrote || len(plan.Report.Changes) != 1 {
				t.Fatalf("prepare: %+v, %v", plan.Report, err)
			}
			assertReceiptUnchanged(t, root, before, legacy, 0o644)
			wantChanges := slices.Clone(plan.Report.Changes)
			// Public presentation fields must not choose what is written or reported.
			plan.Report.Current = false
			plan.Report.Changes[0] = Change{Path: "AGENTS.md", Operation: "remove"}
			plan.Report.Notes[0] = "Caller-edited note"
			report, err := plan.Apply()
			wantNote := fmt.Sprintf("Upgraded .acr-producer-migration.json from schema %d to 4.", version)
			if err != nil || !report.Current || !report.Wrote || report.DryRun || !slices.Equal(report.Notes, []string{wantNote}) || !reflect.DeepEqual(report.Changes, wantChanges) {
				t.Fatalf("Apply: %+v, %v", report, err)
			}
			assertReceiptUnchanged(t, root, before, upgraded, 0o644)
		})
	}
}

func TestLegacyReceiptRefusals(t *testing.T) {
	for _, version := range []int{2, 3} {
		for _, change := range []string{"reviewed-input", "options", "required-field", "output"} {
			t.Run(fmt.Sprintf("schema-%d/%s", version, change), func(t *testing.T) {
				root, opts, original, upgraded := legacyReceiptFixture(t, version)
				reason := "receipt conversion options or required fields differ; restore the original source for a different migration"
				switch change {
				case "reviewed-input":
					scratch := t.TempDir()
					data := fmt.Sprintf(`{"edits":[{"path":"plugins/orbit/skills/check/SKILL.md","sha256":%q,"replace":[{"before":"# Check","after":"# Verify"}]}]}`, strings.TrimPrefix(digest([]byte("# Check\nRun `skills/check/check.sh`.\n")), "sha256:"))
					put(t, scratch, "input.json", data, 0o600)
					opts.ConversionInput = filepath.Join(scratch, "input.json")
					reason = "receipt has no conversion input binding; omit --conversion-input or restore the original source for a different migration"
				case "options":
					opts.PackageVersion = "7.8.9"
				case "required-field":
					put(t, root, ReceiptPath, strings.Replace(original, `"sourcePackage": "upstream/orbit"`, `"sourcePackage": ""`, 1), 0o644)
				case "output":
					put(t, root, "plugins/orbit/skills/check/data.txt", "edited after conversion\n", 0o640)
					reason = "converted output was edited, added or removed; restore it before rerunning this migration"
				}
				assertLegacyReceiptRefuses(t, root, opts, reason, 0o644)
				if change == "reviewed-input" {
					input := opts.ConversionInput
					opts.ConversionInput = ""
					if report, err := Convert(opts); err != nil || !report.Wrote || read(t, root, ReceiptPath) != upgraded {
						t.Fatalf("baseline receipt upgrade: wrote=%v error=%v", report.Wrote, err)
					}
					opts.ConversionInput = input
					assertLegacyReceiptRefuses(t, root, opts, reason, 0o644)
				}
			})
		}
	}
}

func TestConversionDoesNotUsePublicCurrentForReceiptUpgrade(t *testing.T) {
	root, opts := fixture(t)
	plan, err := Prepare(opts)
	if err != nil {
		t.Fatal(err)
	}
	plan.Report.Current = true
	if report, err := plan.Apply(); err != nil || !report.Wrote {
		t.Fatalf("public current flag changed private conversion: wrote=%v error=%v", report.Wrote, err)
	}
	if read(t, root, "plugins/orbit/skills/inspect/SKILL.md") != string(plan.after["plugins/orbit/skills/inspect/SKILL.md"].Content) {
		t.Fatal("conversion edits were not applied")
	}
	absent(t, root, "plugins/orbit/.tessl-plugin/plugin.json")
	absent(t, root, transactionPath)
}

func TestLegacyReceiptFailures(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprintf("schema-%d", version), func(t *testing.T) {
			for _, kind := range []string{"stage-fault", "stage-collision", "stage-missing", "stage-mode-loss", "rename-fault", "receipt-bytes", "receipt-mode", "receipt-symlink", "receipt-directory", "receipt-missing", "sticky-add-before", "sticky-drop-before", "sticky-add-after", "sticky-drop-after", "output-before", "output-after", "commit-fault", "cleanup-fault"} {
				t.Run(kind, func(t *testing.T) { testLegacyReceiptFailure(t, version, kind) })
			}
		})
	}
}

func testLegacyReceiptFailure(t *testing.T, version int, kind string) {
	t.Helper()
	if (kind == "rename-fault" || kind == "cleanup-fault") && os.Geteuid() == 0 {
		t.Skip("requires an unprivileged user for the directory write restriction")
	}
	root, opts, legacy, upgraded := legacyReceiptFixture(t, version)
	receipt := filepath.Join(root, ReceiptPath)
	staged := filepath.Join(root, transactionPath, "receipt.json")
	const sticky = os.ModeSticky | 0o644
	initialMode := os.FileMode(0o644)
	if strings.HasPrefix(kind, "sticky-drop-") || kind == "stage-mode-loss" {
		initialMode = sticky
	}
	put(t, root, ReceiptPath, legacy, initialMode)
	before := treeAt(t, root)
	assertReceiptUnchanged(t, root, before, legacy, initialMode)
	plan, err := Prepare(opts)
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("injected receipt fault")
	early := strings.HasSuffix(kind, "-before")
	stagedReached := false
	report, err := plan.apply(transactionHooks{Before: func(phase, name string) error {
		if phase == "stage" {
			stagedReached = true
			switch kind {
			case "stage-fault":
				return fault
			case "stage-collision":
				put(t, root, transactionPath+"/receipt.json", "occupied", 0o600)
			}
		}
		if phase == "validate" && kind == "output-before" || phase == "write" && kind == "output-after" {
			put(t, root, "plugins/orbit/skills/check/data.txt", "racing output\n", 0o640)
		}
		if phase == "validate" && early || phase == "write" && !early {
			switch kind {
			case "sticky-add-before", "sticky-add-after":
				return os.Chmod(receipt, sticky)
			case "sticky-drop-before", "sticky-drop-after":
				return os.Chmod(receipt, 0o644)
			}
		}
		if phase == "write" {
			switch kind {
			case "stage-missing":
				return os.Remove(staged)
			case "stage-mode-loss":
				return os.Chmod(staged, 0o644)
			case "rename-fault":
				return os.Chmod(root, 0o500)
			case "receipt-bytes":
				put(t, root, ReceiptPath, legacy+"\n", 0o644)
			case "receipt-mode":
				return os.Chmod(filepath.Join(root, ReceiptPath), 0o600)
			case "receipt-symlink", "receipt-directory", "receipt-missing":
				if err := os.Remove(filepath.Join(root, ReceiptPath)); err != nil {
					return err
				}
				if kind == "receipt-symlink" {
					return os.Symlink("AGENTS.md", filepath.Join(root, ReceiptPath))
				}
				if kind == "receipt-directory" {
					return os.Mkdir(filepath.Join(root, ReceiptPath), 0o755)
				}
			}
		}
		if phase == "commit" {
			switch kind {
			case "commit-fault":
				return fault
			case "cleanup-fault":
				return os.Chmod(root, 0o500)
			}
		}
		return nil
	}})
	if kind == "rename-fault" || kind == "cleanup-fault" {
		if restoreErr := os.Chmod(root, 0o700); restoreErr != nil {
			t.Fatal(restoreErr)
		}
		if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "remove transaction staging") || strings.Contains(err.Error(), "save original "+ReceiptPath) != (kind == "rename-fault") {
			t.Fatalf("unexpected %s error: %v", kind, err)
		}
		if removeErr := os.Remove(filepath.Join(root, transactionPath)); removeErr != nil {
			t.Fatalf("expected an empty retained claim after failed cleanup: %v", removeErr)
		}
	}
	wrote := kind == "commit-fault" || kind == "cleanup-fault"
	if err == nil || report.Wrote != wrote || report.Current != wrote || report.DryRun || !wrote && (report.Changes == nil || report.Notes == nil || len(report.Changes) != 0 || len(report.Notes) != 0) {
		t.Fatalf("fault outcome: wrote=%v current=%v changes=%d notes=%v error=%v", report.Wrote, report.Current, len(report.Changes), report.Notes, err)
	}
	if stagedReached == early {
		t.Fatalf("stage reached=%v for early refusal=%v", stagedReached, early)
	}
	switch kind {
	case "stage-fault":
		if !errors.Is(err, fault) {
			t.Fatalf("stage hook error: %v", err)
		}
	case "stage-collision":
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("stage collision error: %v", err)
		}
	case "stage-missing":
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("missing staged receipt error: %v", err)
		}
	}
	if strings.HasPrefix(kind, "receipt-") || strings.HasPrefix(kind, "output-") || strings.HasPrefix(kind, "sticky-") {
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "source_changed" {
			t.Fatalf("changed input error: %v", err)
		}
	}
	if kind == "stage-mode-loss" {
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "unsupported_file_mode" || refusal.Path != ReceiptPath ||
			!strings.Contains(refusal.Reason, "mode 1644, observed mode 0644") {
			t.Fatalf("staged mode mismatch: %v", err)
		}
	}
	wantBytes, wantMode := legacy, initialMode
	switch kind {
	case "receipt-bytes":
		wantBytes += "\n"
	case "receipt-mode":
		wantMode = 0o600
	case "sticky-add-before", "sticky-add-after":
		wantMode = sticky
	case "sticky-drop-before", "sticky-drop-after":
		wantMode = 0o644
	case "commit-fault", "cleanup-fault":
		wantBytes = upgraded
		wantNote := fmt.Sprintf("Upgraded .acr-producer-migration.json from schema %d to 4.", version)
		if (kind == "commit-fault" && !errors.Is(err, fault)) || !slices.Equal(report.Notes, []string{wantNote}) || !slices.Equal(report.Changes, plan.Report.Changes) {
			t.Fatalf("post-publication error lost truthful result: %v, %v", report.Notes, err)
		}
	}
	info, statErr := os.Lstat(filepath.Join(root, ReceiptPath))
	switch kind {
	case "receipt-symlink":
		if statErr != nil || info.Mode()&os.ModeSymlink == 0 || read(t, root, "AGENTS.md") != "Run tessl install foreign/tools. Preserve me.\n" {
			t.Fatal("overwrote racing symlink or target")
		}
	case "receipt-directory":
		if statErr != nil || !info.IsDir() {
			t.Fatal("overwrote racing directory")
		}
	case "receipt-missing":
		if !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatal("recreated removed receipt")
		}
	default:
		if statErr != nil || info.Mode() != wantMode || read(t, root, ReceiptPath) != wantBytes {
			t.Fatal("lost original or published receipt bytes/mode")
		}
	}
	if strings.HasPrefix(kind, "output-") {
		if read(t, root, "plugins/orbit/skills/check/data.txt") != "racing output\n" {
			t.Fatal("overwrote racing output")
		}
	} else if !reflect.DeepEqual(before, treeAt(t, root)) {
		t.Fatal("receipt transaction changed conversion output")
	}
	absent(t, root, transactionPath)
}

func TestLegacyReceiptWriteBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		identical   bool
	}{
		{name: "replacement", phase: "edit"},
		{name: "same bytes and mode", phase: "edit", identical: true},
		{name: "new destination", phase: "install"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts, legacy, _ := legacyReceiptFixture(t, 3)
			before := treeAt(t, root)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			independent, mode := "independently saved receipt\n", os.FileMode(0o640)
			if tc.identical {
				independent, mode = legacy, 0o644
			}
			var savedInfo fs.FileInfo
			report, err := plan.apply(transactionHooks{Before: func(current, name string) error {
				if current != tc.phase || name != ReceiptPath {
					return nil
				}
				if tc.phase == "install" {
					absent(t, root, ReceiptPath)
				}
				save := transactionPath + "/editor-save"
				put(t, root, save, independent, mode)
				var err error
				savedInfo, err = os.Lstat(filepath.Join(root, save))
				if err != nil {
					return err
				}
				return os.Rename(filepath.Join(root, save), filepath.Join(root, ReceiptPath))
			}})
			if err == nil || report.Wrote || report.Current || len(report.Changes) != 0 || len(report.Notes) != 0 {
				t.Fatalf("independent save was not refused: %+v, %v", report, err)
			}
			info, statErr := os.Lstat(filepath.Join(root, ReceiptPath))
			if statErr != nil || savedInfo == nil || !os.SameFile(savedInfo, info) {
				t.Fatalf("independent receipt did not retain its identity: %v", statErr)
			}
			if tc.phase == "edit" {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != ReceiptPath {
					t.Fatalf("expected receipt change refusal: %v", err)
				}
				assertReceiptUnchanged(t, root, before, independent, mode)
				return
			}
			var recovery *IncompleteRollbackError
			if !errors.As(err, &recovery) || !errors.Is(err, fs.ErrExist) ||
				!slices.Equal(recovery.AffectedOutputs, []string{ReceiptPath}) || recovery.BackupDirectory != filepath.Join(root, transactionPath) {
				t.Fatalf("expected retained receipt backup: %v", err)
			}
			if info.Mode() != mode || read(t, root, ReceiptPath) != independent ||
				read(t, root, stageName("original", 0)) != legacy || !reflect.DeepEqual(before, treeAt(t, root)) {
				t.Fatal("installation collision did not preserve both receipts and conversion output")
			}
		})
	}
}

func TestLegacyReceiptDirectoryRollback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		occupied bool
	}{
		{name: "vacant"},
		{name: "occupied by an empty directory", occupied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts, _, _ := legacyReceiptFixture(t, 3)
			before := treeAt(t, root)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			live := filepath.Join(root, ReceiptPath)
			var independent, replacement fs.FileInfo
			report, err := plan.apply(transactionHooks{Before: func(phase, name string) error {
				if name != ReceiptPath {
					return nil
				}
				switch phase {
				case "edit":
					if err := os.Remove(live); err != nil {
						return err
					}
					if err := os.Mkdir(live, 0o750); err != nil {
						return err
					}
					put(t, root, filepath.Join(ReceiptPath, "notes.txt"), "draft notes\n", 0o640)
					independent, err = os.Lstat(live)
					return err
				case "rollback":
					if tc.occupied {
						if err := os.Mkdir(live, 0o700); err != nil {
							return err
						}
						replacement, err = os.Lstat(live)
						return err
					}
				}
				return nil
			}})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != ReceiptPath ||
				report.Wrote || report.Current || len(report.Changes) != 0 || len(report.Notes) != 0 {
				t.Fatalf("changed receipt directory was not refused: %+v, %v", report, err)
			}
			var recovery *IncompleteRollbackError
			where := ReceiptPath
			if tc.occupied {
				if !errors.As(err, &recovery) || !slices.Equal(recovery.AffectedOutputs, []string{ReceiptPath}) ||
					recovery.BackupDirectory != filepath.Join(root, transactionPath) {
					t.Fatalf("expected retained directory for recovery: %v", err)
				}
				info, statErr := os.Lstat(live)
				if statErr != nil || replacement == nil || !os.SameFile(info, replacement) || info.Mode() != replacement.Mode() {
					t.Fatalf("replacement directory changed: %v", statErr)
				}
				absent(t, root, filepath.Join(ReceiptPath, "notes.txt"))
				where = stageName("original", 0)
			} else {
				if errors.As(err, &recovery) {
					t.Fatalf("vacant destination should allow rollback: %v", err)
				}
				absent(t, root, transactionPath)
			}
			info, statErr := os.Lstat(filepath.Join(root, where))
			if statErr != nil || independent == nil || !os.SameFile(info, independent) || info.Mode() != independent.Mode() ||
				read(t, root, filepath.Join(where, "notes.txt")) != "draft notes\n" || !reflect.DeepEqual(before, treeAt(t, root)) {
				t.Fatalf("directory identity, mode, contents, or conversion output changed: %v", statErr)
			}
		})
	}
}

func TestLegacyReceiptInterruption(t *testing.T) {
	// The child exits at an actual publication boundary, bypassing all defers.
	if phase := os.Getenv("ACR_RECEIPT_INTERRUPT_PHASE"); phase != "" {
		plan, err := Prepare(Options{PackageRoot: filepath.Join(os.Getenv("ACR_RECEIPT_INTERRUPT_ROOT"), "plugins/orbit"), Repository: "https://github.com/destination/nebula"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = plan.apply(transactionHooks{Before: func(current, name string) error {
			if current == phase && name == ReceiptPath {
				os.Exit(23)
			}
			return nil
		}})
		t.Fatalf("did not interrupt at %s: %v", phase, err)
	}
	for _, version := range []int{2, 3} {
		for _, phase := range []string{"write", "install", "commit"} {
			t.Run(fmt.Sprintf("schema-%d/%s", version, phase), func(t *testing.T) {
				root, opts, legacy, upgraded := legacyReceiptFixture(t, version)
				before := treeAt(t, root)
				child := exec.Command(os.Args[0], "-test.run=^TestLegacyReceiptInterruption$")
				child.Env = append(os.Environ(), "ACR_RECEIPT_INTERRUPT_PHASE="+phase, "ACR_RECEIPT_INTERRUPT_ROOT="+root)
				out, err := child.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 23 {
					t.Fatalf("child did not interrupt: %v\n%s", err, out)
				}
				want := legacy
				if phase == "commit" {
					want = upgraded
				}
				receipt := ReceiptPath
				if phase == "install" {
					absent(t, root, ReceiptPath)
					receipt = stageName("original", 0)
				}
				info, err := os.Lstat(filepath.Join(root, receipt))
				if err != nil || info.Mode() != 0o644 || read(t, root, receipt) != want || !reflect.DeepEqual(before, treeAt(t, root)) {
					t.Fatal("interruption failed to preserve the complete receipt or made changes to output")
				}
				if phase != "commit" {
					if read(t, root, transactionPath+"/receipt.json") != upgraded {
						t.Fatal("staged receipt is incomplete")
					}
				}
				for _, dry := range []bool{false, true} {
					opts.DryRun = dry
					report, err := Convert(opts)
					var refusal *Error
					if !errors.As(err, &refusal) || refusal.Code != "transaction_conflict" || report.Wrote || read(t, root, receipt) != want {
						t.Fatalf("interrupted claim not preserved: %v", err)
					}
				}
				if phase == "install" {
					if err := os.Link(filepath.Join(root, receipt), filepath.Join(root, ReceiptPath)); err != nil {
						t.Fatal(err)
					}
				}
				// Remove the abandoned claim only once the complete receipt is live.
				if err := os.RemoveAll(filepath.Join(root, transactionPath)); err != nil {
					t.Fatal(err)
				}
				opts.DryRun = false
				if report, err := Convert(opts); err != nil || !report.Current || report.Wrote != (phase != "commit") || read(t, root, ReceiptPath) != upgraded {
					t.Fatalf("recovered rerun: wrote=%v error=%v", report.Wrote, err)
				}
				if report, err := Convert(opts); err != nil || !report.Current || report.Wrote || len(report.Changes) != 0 || len(report.Notes) != 0 {
					t.Fatalf("settled rerun: %+v, %v", report, err)
				}
				absent(t, root, transactionPath)
			})
		}
	}
}

func TestMappingFailureIncludesHookReferences(t *testing.T) {
	for _, skills := range []string{`["skills/inspect","skills/check"]`, `"skills"`, `{"inspect":{"path":"skills/inspect/SKILL.md"},"check":{"path":"skills/check/SKILL.md"}}`} {
		t.Run(skills, func(t *testing.T) {
			root, opts := fixture(t)
			put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":`+skills+`,"nativeHooks":{"claude-code":{"Stop":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/stop.sh"]}]}]}}}`+"\n", 0o644)
			put(t, root, "plugins/orbit/hooks/stop.sh", "#!/bin/sh\nexit 0\n", 0o755)
			put(t, root, "plugins/orbit/skills/check/hook.md", "Run `hooks/stop.sh`.\n", 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{false, true} {
				opts.DryRun = dry
				report, err := Convert(opts)
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" {
					t.Fatalf("dry=%t: missing combined refusal: %v", dry, err)
				}
				want := []Blocker{
					{Path: "plugins/orbit/hooks/stop.sh", Reason: "nativeHooks for hooks/stop.sh on claude-code run on claude-code; converting would also fire on claude-code, codex, cursor. Move the entry into consensus hooks before conversion"},
					{Path: "plugins/orbit/skills/check/hook.md", Reason: "owned reference is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"},
				}
				if !reflect.DeepEqual(blockerReasons(report.Blockers), want) {
					t.Fatalf("dry=%t: incomplete hook inventory: %+v", dry, report.Blockers)
				}
				if report.Wrote || !reflect.DeepEqual(before, treeAt(t, root)) {
					t.Fatal("hook mapping refusal wrote state")
				}
			}
		})
	}
}

func TestMappingFailuresCollectRulesHooksAndPrivatePolicy(t *testing.T) {
	root, opts := fixture(t)
	put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","private":true,"rules":["rules/one.md","rules/two.md","rules/scoped.md"],"skills":["skills/check"],"nativeHooks":{"claude-code":{"Stop":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/one.sh","tessl.json"]},{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/two.sh"]}]}]}}}`, 0o644)
	put(t, root, "LICENSE", "Root license must remain published.\n", 0o644)
	put(t, root, "NOTICE", "Unpackaged notice.\n", 0o644)
	put(t, root, "plugins/orbit/LICENSE", "Unpackaged package license.\n", 0o644)
	put(t, root, "plugins/orbit/rules/scoped.md", "---\nalwaysApply: false\napplyTo: tessl.json — Tessl config\n---\n# Scoped\n", 0o644)
	for _, name := range []string{"one", "two"} {
		put(t, root, "plugins/orbit/rules/"+name+".md", "# Rule\n", 0o644)
		put(t, root, "plugins/orbit/hooks/"+name+".sh", "#!/bin/sh\nexit 0\n", 0o755)
	}
	want := []Blocker{{Path: "plugins/orbit/.tessl-plugin/plugin.json", Reason: `private: true cannot be honored because visibility of "https://github.com/destination/nebula" could not be read; confirm the repository is private or internal on GitHub, then retry`}}
	const noticeReason = "required license/notice file is outside the published inventory; place it at a supported root license path or inside a declared artifact before clean conversion"
	want = append(want, Blocker{Path: "NOTICE", Reason: noticeReason}, Blocker{Path: "plugins/orbit/LICENSE", Reason: noticeReason})
	want = append(want, Blocker{Path: "plugins/orbit/rules/scoped.md", Reason: "Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)", Lines: []int{3}})
	for _, name := range []string{"one", "two"} {
		want = append(want, Blocker{Path: "plugins/orbit/hooks/" + name + ".sh", Reason: "nativeHooks for hooks/" + name + ".sh on claude-code run on claude-code; converting would also fire on claude-code, codex, cursor. Move the entry into consensus hooks before conversion"})
	}
	for _, name := range []string{"one", "two"} {
		want = append(want, Blocker{Path: "plugins/orbit/rules/" + name + ".md", Reason: "rule rules/" + name + ".md has no YAML frontmatter; set alwaysApply and convert again"})
	}
	sort.SliceStable(want, func(i, j int) bool { return want[i].Path < want[j].Path })
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		var refusal *Error
		match := slices.EqualFunc(report.Blockers, want, func(got, want Blocker) bool {
			return got.Path == want.Path && got.Reason == want.Reason && slices.Equal(got.Lines, want.Lines)
		})
		if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || !match {
			t.Fatalf("dry=%t: blockers=%+v error=%v; want %+v", dry, report.Blockers, err, want)
		}
		text := FormatText(report)
		for _, blocker := range report.Blockers {
			if blocker.Path == "plugins/orbit/.tessl-plugin/plugin.json" || blocker.Reason == noticeReason {
				if split := strings.ReplaceAll(blocker.Reason, "; ", "\n    "); !strings.Contains(text, blocker.Path+": "+split+"\n") {
					t.Fatalf("dry=%t: text report lacks %q split into cause and fix lines:\n%s", dry, blocker.Reason, text)
				}
			}
		}
		if report.Wrote || !reflect.DeepEqual(before, treeAt(t, root)) {
			t.Fatal("combined mapping refusal wrote state")
		}
		absent(t, root, ReceiptPath)
		absent(t, root, transactionPath)
	}
}

func TestMappingOperationalErrorsAreNotManualMigration(t *testing.T) {
	for _, kind := range []string{"invalid-path", "missing-file", "invalid-version", "invalid-source", "unpublishable-content", "mixed-validation", "malformed-frontmatter"} {
		t.Run(kind, func(t *testing.T) {
			root, opts := fixture(t)
			switch kind {
			case "invalid-path":
				put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["../escape"]}`, 0o644)
			case "missing-file":
				if err := os.Remove(filepath.Join(opts.PackageRoot, "skills/check/SKILL.md")); err != nil {
					t.Fatal(err)
				}
			case "invalid-version":
				opts.PackageVersion = "invalid"
			case "invalid-source":
				opts.Repository = "https://elsewhere.test/upstream/orbit"
			case "unpublishable-content":
				put(t, root, "plugins/orbit/skills/check/cache.pyc", "bytecode", 0o644)
			case "mixed-validation":
				put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","rules":["rules/scoped.md"],"skills":["skills/missing"]}`, 0o644)
				put(t, root, "plugins/orbit/rules/scoped.md", "---\nalwaysApply: false\napplyTo: /absolute — scope\n---\n# Scoped\n", 0o644)
			case "malformed-frontmatter":
				put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","rules":["rules/bad.md"]}`, 0o644)
				put(t, root, "plugins/orbit/rules/bad.md", "---\nalwaysApply: [\n---\n# Bad YAML\n", 0o644)
			}
			_, _, want := tesslplugin.Map(tesslplugin.Options{PackageRoot: opts.PackageRoot, DryRun: true}, opts.Repository, opts.PackageVersion)
			if want == nil {
				t.Fatal("fixture must fail mapping")
			}
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				if err == nil || err.Error() != want.Error() || len(report.Blockers) != 0 || report.Wrote || !reflect.DeepEqual(before, treeAt(t, root)) {
					t.Fatalf("dry=%t: report=%+v err=%v; want ordinary error %v with zero writes", dry, report, err, want)
				}
			}
		})
	}
}

func TestLicenseInventoryCollisionRemainsInvalidPath(t *testing.T) {
	// MapFS preserves Linux-like case-sensitive file/directory occupancy on all hosts.
	image := fstest.MapFS{
		"LICENSE":                           {Data: []byte("MIT\n")},
		"license/pkg/skills/check/SKILL.md": {Data: []byte("# Check\n")},
	}
	value := manifest.Manifest{
		SchemaVersion: manifest.CurrentSchemaVersion, Name: "example/manual", Version: "1.2.3",
		Source:    manifest.Source{Repository: "https://github.com/example/manual"},
		Artifacts: manifest.Artifacts{Skills: []manifest.SkillArtifact{{ID: "check", Path: "license/pkg/skills/check"}}},
	}
	_, err := manifest.PlannedPackageFilesFS(image, value)
	const want = `manifest validation failed: invalid_path at license/pkg/skills/check/SKILL.md: distribution path "license/pkg/skills/check/SKILL.md" occupies "license", which conflicts with "LICENSE" under canonical normalization and Unicode full case folding (including file/directory occupancy); rename the conflicting or unsafe source path and update its declarations before retrying`
	var invalid *manifest.ValidationErrors
	if !errors.As(err, &invalid) || len(invalid.Issues) != 1 || invalid.Issues[0].Code != manifest.CodeInvalidPath || err.Error() != want {
		t.Fatalf("error=%v; want invalid_path: %s", err, want)
	}
}

func TestVersionOverrideAndReceiptBinding(t *testing.T) {
	for _, change := range []string{"options", "content", "mode", "addition", "receipt-version", "receipt-json"} {
		t.Run(change, func(t *testing.T) {
			root, opts := fixture(t)
			opts.PackageVersion = "7.8.9"
			result, err := Convert(opts)
			if err != nil {
				t.Fatal(err)
			}
			if result.Version != "7.8.9" {
				t.Fatal("override ignored")
			}
			switch change {
			case "options":
				opts.PackageVersion = "7.8.10"
			case "content":
				put(t, root, "plugins/orbit/skills/check/data.txt", "edited", 0o640)
			case "mode":
				if err := os.Chmod(filepath.Join(root, "plugins/orbit/skills/check/check.sh"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "addition":
				put(t, root, "plugins/orbit/skills/check/new.txt", "new", 0o644)
			case "receipt-version":
				put(t, root, ReceiptPath, strings.Replace(read(t, root, ReceiptPath), `"schemaVersion": 4`, `"schemaVersion": 99`, 1), 0o600)
			case "receipt-json":
				put(t, root, ReceiptPath, "invalid", 0o600)
			}
			before := treeAt(t, root)
			receiptBefore := read(t, root, ReceiptPath)
			report, err := Convert(opts)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "receipt_conflict" || report.Wrote || report.Current {
				t.Fatalf("report=%+v error=%v", report, err)
			}
			var want string
			switch change {
			case "receipt-version":
				want = "receipt schema version 99 is not supported; current schema version is 4. Restore the original receipt or source checkout."
			case "options":
				want = "receipt conversion options or required fields differ; restore the original source for a different migration"
			}
			if want != "" && refusal.Reason != want {
				t.Fatalf("reason=%q; want %q", refusal.Reason, want)
			}
			assertReceiptUnchanged(t, root, before, receiptBefore, 0o600)
		})
	}
}

func TestReceiptVersionSpecificDecoding(t *testing.T) {
	for _, version := range []int{2, 3, 4} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			var root, canonical string
			var opts Options
			switch version {
			case 2:
				root, opts, canonical, _ = legacyReceiptFixture(t, 2)
			case 3:
				root, opts, canonical = schema3ReceiptFixture(t)
			case 4:
				root, opts = fixture(t)
				if _, err := Convert(opts); err != nil {
					t.Fatal(err)
				}
				canonical = read(t, root, ReceiptPath)
			}
			before := treeAt(t, root)
			var snapshots struct {
				Source map[string]json.RawMessage
				Output map[string]json.RawMessage
			}
			if err := json.Unmarshal([]byte(canonical), &snapshots); err != nil {
				t.Fatal(err)
			}
			const sourcePath = `".github/workflows/publish.yml"`
			const outputPath = `"agent-plugin.yaml"`
			type receiptCase struct{ name, old, new string }
			cases := []receiptCase{
				{"unknown", "{", `{"unrecognized-receipt-member":null,`},
				{"trailing-object", canonical, canonical + "{}"},
				{"non-object", canonical, "[]"},
				{"null-object", canonical, "null"},
				{"invalid-utf8", "upstream/orbit", "\xff"},
				{"absent-version", fmt.Sprintf(`"schemaVersion": %d,`, version), ""},
				{"null-version", fmt.Sprintf(`"schemaVersion": %d`, version), `"schemaVersion": null`},
				{"string-version", fmt.Sprintf(`"schemaVersion": %d`, version), fmt.Sprintf(`"schemaVersion": "%d"`, version)},
				{"duplicate-version", "{", fmt.Sprintf(`{"schemaVersion":%d,`, version)},
				{"case-aliased-version", `"schemaVersion"`, `"SchemaVersion"`},
				{"escape-equivalent-version", "{", fmt.Sprintf(`{"schema\u0056ersion":%d,`, version)},
				{"duplicate-options-member", `"options": {`, `"options": {"packageRoot":"plugins/orbit",`},
				{"case-aliased-options-member", `"repository"`, `"Repository"`},
				{"escape-equivalent-options-member", `"options": {`, `"options": {"package\u0052oot":"plugins/orbit",`},
				{"duplicate-artifact-member", `"id": "check"`, `"id":"check", "id": "check"`},
				{"case-aliased-artifact-member", `"id"`, `"ID"`},
				{"escape-equivalent-fingerprint-member", `"mode": 420`, `"m\u006fde":420, "mode": 420`},
				{"duplicate-source-path", sourcePath, sourcePath + ":" + string(snapshots.Source[".github/workflows/publish.yml"]) + "," + sourcePath},
				{"duplicate-output-path", outputPath + ": {", outputPath + ":" + string(snapshots.Output["agent-plugin.yaml"]) + "," + outputPath + ": {"},
			}
			if version < 4 {
				cases = append(cases, receiptCase{"cross-version-digest", "{", `{"conversionInputSha256":"",`})
			} else {
				cases = append(cases,
					receiptCase{"empty-digest", "{", `{"conversionInputSha256":"",`},
					receiptCase{"null-digest", "{", `{"conversionInputSha256":null,`},
					receiptCase{"non-string-digest", "{", `{"conversionInputSha256":false,`},
					receiptCase{"duplicate-digest", "{", `{"conversionInputSha256":"", "conversionInputSha256":"",`},
					receiptCase{"case-aliased-digest", "{", `{"ConversionInputSha256":"",`},
					receiptCase{"escape-equivalent-digest", "{", `{"conversionInputSha256":"", "conversionInputSha\u003256":"",`},
				)
			}
			if version > 2 {
				cases = append(cases, receiptCase{"legacy-agent", `"options": {`, `"options": {"agent":"",`})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					data := strings.Replace(canonical, tc.old, tc.new, 1)
					if data == canonical {
						t.Fatal("case did not change receipt")
					}
					put(t, root, ReceiptPath, data, 0o640)
					for _, dry := range []bool{true, false} {
						opts.DryRun = dry
						report, err := Convert(opts)
						var refusal *Error
						if !errors.As(err, &refusal) || refusal.Code != "receipt_conflict" || refusal.Path != ReceiptPath || refusal.Reason != "invalid receipt; restore the original receipt or source checkout" || report.Current || report.Wrote || len(report.Changes) != 0 {
							t.Fatalf("dry=%v report=%+v error=%v", dry, report, err)
						}
						assertReceiptUnchanged(t, root, before, data, 0o640)
					}
				})
			}
		})
	}
}

func TestDeterministicPublisherPermissions(t *testing.T) {
	const sourcePath = ".github/workflows/publish.yml"
	const originalPermissions = "permissions:\n  contents: write\n  pull-requests: write\n"
	for _, tc := range []struct {
		name, permissions string
		refuse            bool
	}{
		{name: "implicit"},
		{name: "contents-write", permissions: "permissions:\n  contents: write\n"},
		{name: "both-write", permissions: originalPermissions},
		{name: "pull-requests-only", permissions: "permissions:\n  pull-requests: write\n", refuse: true},
		{name: "empty-map", permissions: "permissions: {}\n", refuse: true},
		{name: "contents-read", permissions: "permissions:\n  contents: read\n", refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			source := strings.Replace(fixturePublisher, originalPermissions, tc.permissions, 1)
			put(t, root, sourcePath, source+independentTestJob, 0o644)
			if tc.refuse {
				before := treeAt(t, root)
				opts.DryRun = true
				report, err := Convert(opts)
				want := Blocker{Path: sourcePath, Reason: "unsupported Tessl workflow/review policy: explicit publication permissions must include contents: write"}
				if err == nil || report.Wrote || !slices.ContainsFunc(report.Blockers, func(b Blocker) bool { return b.Path == want.Path && b.Reason == want.Reason }) {
					t.Fatalf("want permissions refusal, got wrote=%v blockers=%+v err=%v", report.Wrote, report.Blockers, err)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatal("refusal changed source")
				}
				absent(t, root, publishWorkflowPath)
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
				return
			}
			report, err := Convert(opts)
			if err != nil || !report.Wrote {
				t.Fatalf("expected conversion, got wrote=%v blockers=%+v err=%v", report.Wrote, report.Blockers, err)
			}
			if got := read(t, root, publishWorkflowPath); !strings.Contains(got, "\npermissions:\n  contents: write\njobs:\n") {
				t.Fatalf("unexpected generated publisher permissions: %s", got)
			}
			header, _, _ := strings.Cut(source, "  publish:\n")
			if got := read(t, root, sourcePath); got != header+independentTestJob {
				t.Fatalf("retained workflow changed: %s", got)
			}
		})
	}
}

func TestReceiptReplayAcceptsJSONFormatting(t *testing.T) {
	root, opts, canonical := schema3ReceiptFixture(t)
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(upgradeOracle(canonical)), &members); err != nil {
		t.Fatal(err)
	}
	// Marshal the object in a different member order and escape one name.
	reordered, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	data := " \n" + strings.Replace(string(reordered), `"schemaVersion"`, `"schema\u0056ersion"`, 1) + "\n\t"
	put(t, root, ReceiptPath, data, 0o640)
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		if err != nil || !report.Current || report.Wrote || len(report.Changes) != 0 || len(report.Notes) != 0 {
			t.Fatalf("dry=%t report=%+v error=%v", dry, report, err)
		}
		assertReceiptUnchanged(t, root, before, data, 0o640)
	}
}

func TestRefuseUnsupportedBeforeWrites(t *testing.T) {
	cases := []struct{ name, path, body string }{
		{"configuration", "plugins/orbit/skills/check/custom.py", "open('tessl.json', 'w').write(data)\n"},
		{"dependency", "plugins/orbit/skills/check/SKILL.md", "Run `tessl install other/package`.\n"},
		{"dynamic", "plugins/orbit/skills/check/check.sh", "#!/bin/sh\nROOT=\".tessl/plugins/upstream/orbit\"\n\"$ROOT/$HELPER\"\n"},
		{"dynamic-suffix", "plugins/orbit/skills/check/SKILL.md", "Run `skills/check/check.sh${SUFFIX}`.\n"},
		{"nested-dynamic", "plugins/orbit/skills/check/check.sh", "#!/bin/sh\nplugins/orbit/skills/check/${HELPER}\n"},
		{"unknown-command", "plugins/orbit/skills/check/check.sh", "#!/bin/sh\ntessl frobnicate --custom\n"},
		{"subprocess-command", "plugins/orbit/skills/check/custom.py", "subprocess.run(['tessl', 'custom'])\n"},
		{"compact-json", "plugins/orbit/skills/check/paths.json", `{"path":".tessl/plugins/upstream/orbit/skills/check/check.sh"}`},
		{"opaque-call", "plugins/orbit/skills/check/custom.py", `open("skills/check/data.txt")`},
		{"missing", "plugins/orbit/skills/check/SKILL.md", "Run `skills/check/missing.sh`.\n"},
		{"aggregate-directory", "plugins/orbit/skills/check/SKILL.md", "Read `.tessl/plugins/upstream/orbit/skills/`.\n"},
		{"review", ".github/workflows/review.yml", "on: pull_request\njobs:\n  review:\n    steps:\n      - run: tessl review run --threshold 85\n"},
		{"mixed", ".github/workflows/publish.yml", strings.Replace(fixturePublisher, "      - uses: tesslio/patch-version-publish@v1", "      - run: ./custom.sh\n      - uses: tesslio/patch-version-publish@v1", 1)},
		{"notice", "NOTICE", "Upstream notice must be distributed.\n"},
		{"nested-license", "plugins/orbit/LICENSE", "Upstream license must be distributed.\n"},
		{"collision", "agent-plugin.yaml", "existing manifest\n"},
		{"workflow-collision", publishWorkflowPath, "existing publish\n"},
		{"another-package", "other/.tessl-plugin/plugin.json", `{"name":"other/one","version":"1.0.0"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			put(t, root, tc.path, tc.body, 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				if err == nil || report.Wrote {
					t.Fatalf("unsupported source accepted: %+v %v", report, err)
				}
				found := false
				for _, b := range report.Blockers {
					if b.Path == tc.path {
						found = true
					}
				}
				if !found {
					t.Fatalf("missing actionable path %s: %+v %v", tc.path, report.Blockers, err)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatal("refusal changed source")
				}
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
			}
		})
	}
}

func TestCleanConversionRootLicenses(t *testing.T) {
	for _, name := range []string{"LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "LICENCE.md", "LICENCE.txt", "COPYING", "COPYING.md", "COPYING.txt", "UNLICENSE", "UNLICENSE.md", "UNLICENSE.txt"} {
		t.Run(name, func(t *testing.T) {
			root, opts := fixture(t)
			const notice = "Original notice, verbatim.\x00\r\n"
			put(t, root, name, notice, 0o644)
			want := []string{name, manifest.Filename, "plugins/orbit/skills/check/LICENSE", "plugins/orbit/skills/check/SKILL.md", "plugins/orbit/skills/check/check.sh", "plugins/orbit/skills/check/data.txt", "plugins/orbit/skills/inspect/SKILL.md"}
			sort.Strings(want)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				if err != nil || report.Wrote != !dry || len(report.Blockers) != 0 || !reflect.DeepEqual(report.PublishedFiles, want) {
					t.Fatalf("dry=%v: report=%+v, err=%v; want inventory %v", dry, report, err, want)
				}
				if got := read(t, root, name); got != notice {
					t.Fatalf("license bytes = %q; want %q", got, notice)
				}
			}
			_, files, err := manifest.LoadListed(root, nil)
			if err != nil || !reflect.DeepEqual(files, want) {
				t.Fatalf("converted inventory = %v, %v; want %v", files, err, want)
			}
		})
	}
}

func TestRootSelectedConversionRefusesLicenseRewrites(t *testing.T) {
	for _, name := range []string{"LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "LICENCE.md", "LICENCE.txt", "COPYING", "COPYING.md", "COPYING.txt", "UNLICENSE", "UNLICENSE.md", "UNLICENSE.txt"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit","skills":["skills/check"]}`+"\n", 0o644)
			put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
			put(t, root, "skills/check/check.sh", "#!/bin/sh\nexit 0\n", 0o755)
			const notice = "Original attribution: [helper](.tessl/plugins/upstream/orbit/skills/check/check.sh).\r\n"
			put(t, root, name, notice, 0o644)
			before := treeAt(t, root)
			want := []Blocker{{Path: name, Reason: "owned reference in license/notice text cannot be rewritten while preserving its bytes"}}
			for _, dry := range []bool{true, false} {
				report, err := Convert(Options{PackageRoot: root, Repository: "https://github.com/destination/nebula", DryRun: dry})
				if err == nil || report.Wrote || !reflect.DeepEqual(blockerReasons(report.Blockers), want) {
					t.Fatalf("dry=%v: blockers=%+v, wrote=%v, err=%v; want %+v", dry, report.Blockers, report.Wrote, err, want)
				}
				if got := read(t, root, name); got != notice {
					t.Fatalf("license bytes = %q; want %q", got, notice)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatal("refused license rewrite changed source")
				}
				assertCorrection14NoResidue(t, root)
			}
		})
	}
}

func TestSuffixedSourceRootNoticesRefuseCleanConversion(t *testing.T) {
	for _, selected := range []string{".", "plugins/orbit"} {
		for _, name := range []string{"LICENSE-MIT", "LICENSE.APACHE"} {
			for _, ownedReference := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/owned=%v", selected, name, ownedReference), func(t *testing.T) {
					root := t.TempDir()
					put(t, root, ".git/HEAD", "ref: refs/heads/main\n", 0o644)
					put(t, root, filepath.Join(selected, ".tessl-plugin/plugin.json"), `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check"]}`+"\n", 0o644)
					put(t, root, filepath.Join(selected, "skills/check/SKILL.md"), "# Check\n", 0o644)
					put(t, root, filepath.Join(selected, "skills/check/check.sh"), "#!/bin/sh\nexit 0\n", 0o755)
					notice := "Original notice.\r\n"
					reason := "required license/notice file is outside the published inventory; place it at a supported root license path or inside a declared artifact before clean conversion"
					if ownedReference {
						notice = "Original attribution: [helper](.tessl/plugins/upstream/orbit/skills/check/check.sh).\r\n"
						reason = "owned reference in license/notice text cannot be rewritten while preserving its bytes"
					}
					source := filepath.ToSlash(filepath.Join(selected, name))
					put(t, root, source, notice, 0o644)
					before := treeAt(t, root)
					want := []Blocker{{Path: source, Reason: reason}}
					for _, dry := range []bool{true, false} {
						report, err := Convert(Options{PackageRoot: filepath.Join(root, selected), Repository: "https://github.com/destination/nebula", DryRun: dry})
						if err == nil || report.Wrote || !reflect.DeepEqual(blockerReasons(report.Blockers), want) {
							t.Fatalf("dry=%v: %+v, %v", dry, report, err)
						}
						if !matches(before, treeAt(t, root)) || read(t, root, source) != notice {
							t.Fatal("refusal changed notice bytes or source")
						}
					}
				})
			}
		}
	}
}

func TestRejectUnsafeAndAmbiguousSources(t *testing.T) {
	for _, kind := range []string{"leaf-symlink", "directory-symlink", "escape", "disagree", "transaction-collision", "receipt-symlink", "invalid-version"} {
		t.Run(kind, func(t *testing.T) {
			root, opts := fixture(t)
			switch kind {
			case "leaf-symlink":
				if err := os.Symlink("data.txt", filepath.Join(root, "plugins/orbit/skills/check/link")); err != nil {
					t.Fatal(err)
				}
			case "directory-symlink":
				if err := os.Symlink("orbit", filepath.Join(root, "plugins/link")); err != nil {
					t.Fatal(err)
				}
				opts.PackageRoot = filepath.Join(root, "plugins/link")
			case "escape":
				put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"1.0.0","skills":["../../outside"]}`, 0o644)
			case "disagree":
				put(t, root, "plugins/orbit/tile.json", `{"name":"another/name","version":"1.0.0","skills":[]}`, 0o644)
			case "transaction-collision":
				put(t, root, transactionPath, "do not remove", 0o644)
			case "receipt-symlink":
				if err := os.Symlink("AGENTS.md", filepath.Join(root, ReceiptPath)); err != nil {
					t.Fatal(err)
				}
			case "invalid-version":
				opts.PackageVersion = "not-semver"
			}
			_, err := Convert(opts)
			if err == nil {
				t.Fatal("unsafe source accepted")
			}
			if read(t, root, "AGENTS.md") != "Run tessl install foreign/tools. Preserve me.\n" {
				t.Fatal("unrelated file touched")
			}
			absent(t, root, "agent-plugin.yaml")
		})
	}
}

func TestSourceRacesAndRollback(t *testing.T) {
	for _, kind := range []string{"before", "mode", "edit", "write", "commit", "collision", "rollback-fault", "rollback-parent"} {
		t.Run(kind, func(t *testing.T) {
			root, opts := fixture(t)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			fault := errors.New("injected filesystem fault")
			const inspect = "plugins/orbit/skills/inspect"
			const inspectSkill = inspect + "/SKILL.md"
			hooks := transactionHooks{Before: func(phase, name string) error {
				switch kind {
				case "before":
					if phase == "validate" {
						put(t, root, "plugins/orbit/skills/check/data.txt", "racing edit", 0o640)
					}
				case "mode":
					if phase == "validate" {
						if err := os.Chmod(filepath.Join(root, "plugins/orbit/skills/check/check.sh"), 0o644); err != nil {
							t.Fatal(err)
						}
					}
				case "edit":
					if phase == "edit" && name == "agent-plugin.yaml" {
						return fault
					}
				case "write", "rollback-fault":
					if phase == "write" && name == "plugins/orbit/skills/inspect/SKILL.md" {
						return fault
					}
				case "commit":
					if phase == "commit" {
						return fault
					}
				case "rollback-parent":
					if phase == "commit" {
						if err := os.Rename(filepath.Join(root, inspect), filepath.Join(root, inspect+"-saved")); err != nil {
							t.Fatal(err)
						}
						put(t, root, inspect, "independent edit", 0o640)
						return fault
					}
				case "collision":
					if phase == "write" && name == "agent-plugin.yaml" {
						put(t, root, name, "racing creation", 0o644)
					}
				}
				if kind == "rollback-fault" && phase == "rollback" && name == "plugins/orbit/skills/inspect/SKILL.md" {
					return errors.New("injected restore fault")
				}
				return nil
			}}
			report, err := plan.apply(hooks)
			if err == nil || report.Wrote {
				t.Fatalf("fault accepted: %+v %v", report, err)
			}
			switch kind {
			case "before":
				if read(t, root, "plugins/orbit/skills/check/data.txt") != "racing edit" {
					t.Fatal("overwrote racing source")
				}
			case "mode":
				info, e := os.Stat(filepath.Join(root, "plugins/orbit/skills/check/check.sh"))
				if e != nil || info.Mode().Perm() != 0o644 {
					t.Fatal("overwrote racing mode")
				}
			case "collision":
				if read(t, root, "agent-plugin.yaml") != "racing creation" {
					t.Fatal("overwrote collision")
				}
			case "rollback-fault", "rollback-parent":
				var recovery *IncompleteRollbackError
				if !errors.As(err, &recovery) || !errors.Is(err, fault) ||
					!slices.Equal(recovery.AffectedOutputs, []string{inspectSkill}) ||
					recovery.BackupDirectory != filepath.Join(root, transactionPath) {
					t.Fatalf("rollback error hidden: %v", err)
				}
				if _, e := os.Stat(recovery.BackupDirectory); e != nil {
					t.Fatal("recovery evidence discarded")
				}
				if kind == "rollback-fault" && !strings.Contains(err.Error(), "injected restore fault") {
					t.Fatalf("restore fault hidden: %v", err)
				}
				if kind == "rollback-parent" && (read(t, root, inspect) != "independent edit" ||
					!strings.Contains(err.Error(), "symlink or non-directory parent")) {
					t.Fatalf("parent-check failure lost the edit or diagnostic: %v", err)
				}
				absent(t, root, ReceiptPath)
				return
			default:
				if !matches(before, treeAt(t, root)) {
					t.Fatal("rollback failed to restore bytes and modes")
				}
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
		})
	}
}

func TestWriteBoundaryRejectsParentSymlinkRace(t *testing.T) {
	root, opts := fixture(t)
	outside := t.TempDir()
	put(t, outside, "sentinel", "unchanged", 0o644)
	plan, err := Prepare(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = plan.apply(transactionHooks{Before: func(phase, name string) error {
		if phase == "write" && name == publishWorkflowPath {
			if err := os.Rename(filepath.Join(root, ".github/workflows"), filepath.Join(root, ".github/original-workflows")); err != nil {
				return err
			}
			return os.Symlink(outside, filepath.Join(root, ".github/workflows"))
		}
		return nil
	}})
	if err == nil {
		t.Fatal("followed a racing parent symlink")
	}
	if read(t, outside, "sentinel") != "unchanged" {
		t.Fatal("outside content changed")
	}
	absent(t, outside, "acr-publish.yml")
	absent(t, root, ReceiptPath)
	absent(t, root, transactionPath)
}

func TestStandalonePackageAndReadOnlyMapping(t *testing.T) {
	root, opts := fixture(t)
	// Without a checkout marker the selected directory is the source boundary.
	if err := os.Remove(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	before := treeAt(t, root)
	opts.DryRun = true
	report, err := Convert(opts)
	if err != nil {
		t.Fatal(err)
	}
	if report.RepositoryRoot != opts.PackageRoot || report.Version != "2.3.4" {
		t.Fatalf("standalone=%+v", report)
	}
	if !matches(before, treeAt(t, root)) {
		t.Fatal("standalone preview wrote source")
	}
}

func assertCorrection14NoResidue(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{ReceiptPath, transactionPath, manifest.Filename} {
		absent(t, root, name)
	}
}

func assertCorrection14Applied(t *testing.T, root string, plan Plan) {
	t.Helper()
	for _, change := range plan.Report.Changes {
		if change.Operation == "remove" {
			absent(t, root, change.Path)
			continue
		}
		if read(t, root, change.Path) != change.After {
			t.Fatalf("advertised bytes differ: %s", change.Path)
		}
		info, err := os.Stat(filepath.Join(root, change.Path))
		if err != nil || uint32(info.Mode().Perm()) != change.AfterMode {
			t.Fatalf("advertised mode differs: %s %v", change.Path, err)
		}
	}
	absent(t, root, transactionPath)
}

func TestCorrection14ApplyRejectsInternalModeZeroBeforeClaim(t *testing.T) {
	for _, operation := range []string{"create", "modify"} {
		t.Run(operation, func(t *testing.T) {
			root, opts := fixture(t)
			p, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			original := treeAt(t, root)
			p.changes = append(p.changes, Change{Path: "unsafe", Operation: operation, After: "data", AfterMode: 0})
			// The public report is deliberately innocent; internal operations govern Apply.
			report, err := p.apply(transactionHooks{Before: func(phase, name string) error {
				if phase == "edit" || phase == "write" {
					t.Fatal("unsafe operation reached edits")
				}
				return nil
			}})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "unsupported_file_mode" || refusal.Path != "unsafe" || report.Wrote {
				t.Fatalf("mode refusal: %+v %v", report, err)
			}
			if !matches(original, treeAt(t, root)) {
				t.Fatal("refusal changed input")
			}
			assertCorrection14NoResidue(t, root)
		})
	}
}

func TestCorrection14SelectedAncestorAlias(t *testing.T) {
	for _, inGit := range []bool{false, true} {
		for _, relative := range []bool{false, true} {
			t.Run(fmt.Sprintf("git=%t/relative=%t", inGit, relative), func(t *testing.T) {
				base := t.TempDir()
				real := filepath.Join(base, "real")
				selected := filepath.Join(real, "selected")
				put(t, selected, ".tessl-plugin/plugin.json", `{"name":"origin/demo","version":"1.2.3","skills":["skills/check"]}`, 0644)
				put(t, selected, "skills/check/SKILL.md", "# Check\nOrdinary content.\n", 0644)
				if inGit {
					if err := os.Mkdir(filepath.Join(real, ".git"), 0755); err != nil {
						t.Fatal(err)
					}
				}
				alias := filepath.Join(base, "alias")
				if err := os.Symlink(real, alias); err != nil {
					t.Fatal(err)
				}
				put(t, base, "outside.txt", "outside sentinel", 0640)
				target := filepath.Join(alias, "selected")
				if relative {
					t.Chdir(base)
					target = "alias/selected"
				}
				original := treeAt(t, real)
				for _, dry := range []bool{true, false} {
					report, err := Convert(Options{PackageRoot: target, Repository: "https://github.com/destination/demo", DryRun: dry})
					var refusal *Error
					if !errors.As(err, &refusal) || refusal.Code != "unsafe_path" || report.Wrote {
						t.Fatalf("custom ancestor alias accepted: %+v %v", report, err)
					}
					if !matches(original, treeAt(t, real)) || read(t, base, "outside.txt") != "outside sentinel" {
						t.Fatal("alias refusal changed inventory")
					}
				}
				opts := Options{PackageRoot: selected, Repository: "https://github.com/destination/demo"}
				p, err := Prepare(opts)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = p.Apply(); err != nil {
					t.Fatal(err)
				}
				assertCorrection14Applied(t, p.root, p)
				current, err := Prepare(opts)
				if err != nil || !current.Report.Current {
					t.Fatalf("regular path rerun: %v", err)
				}
			})
		}
	}
}

func correction14ReadACL(t *testing.T, filename string) string {
	t.Helper()
	username, err := exec.Command("id", "-un").Output()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("chmod", "+a", "user:"+strings.TrimSpace(string(username))+" allow read", filename).CombinedOutput(); err != nil {
		t.Fatalf("ACL setup: %v %s", err, out)
	}
	if err := os.Chmod(filename, 0); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filename)
	if err != nil || info.Mode().Perm() != 0 {
		t.Fatalf("mode-000 setup: %v", err)
	}
	if _, err := os.ReadFile(filename); err != nil {
		t.Fatalf("ACL-readable fixture is not readable: %v", err)
	}
	return correction14ACL(t, filename)
}

func correction14ACL(t *testing.T, filename string) string {
	t.Helper()
	out, err := exec.Command("ls", "-lde", filename).Output()
	if err != nil {
		t.Fatal(err)
	}
	_, acl, _ := strings.Cut(string(out), "\n")
	if !strings.Contains(acl, "allow read") {
		t.Fatalf("missing actual read ACL: %s", out)
	}
	return acl
}

func TestCorrection14NativeReadableZeroModes(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getuid() == 0 {
		t.Skip("native ACL controls require nonroot macOS; portable mode guards run separately")
	}
	for _, scenario := range []string{"rewrite", "unchanged", "metadata-delete", "rollback", "rollback-failure"} {
		t.Run(scenario, func(t *testing.T) {
			root, opts := fixture(t)
			name := "plugins/orbit/.tessl-plugin/plugin.json"
			if scenario == "rewrite" {
				name = "plugins/orbit/skills/inspect/SKILL.md"
			}
			if scenario == "unchanged" {
				name = "plugins/orbit/skills/check/data.txt"
			}
			filename := filepath.Join(root, name)
			acl := correction14ReadACL(t, filename)
			info, err := os.Stat(filename)
			if err != nil {
				t.Fatal(err)
			}
			old := read(t, root, name)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				p, err := Prepare(opts)
				if !matches(before, treeAt(t, root)) {
					t.Fatal("planning mutated source")
				}
				if scenario == "rewrite" {
					var refusal *Error
					if !errors.As(err, &refusal) || refusal.Code != "unsupported_file_mode" || refusal.Path != name || p.receipt != nil {
						t.Fatalf("mode refusal: %v", err)
					}
					assertCorrection14NoResidue(t, root)
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if dry {
					continue
				}
				if strings.HasPrefix(scenario, "rollback") {
					moved := false
					_, err = p.apply(transactionHooks{Before: func(phase, current string) error {
						if phase == "commit" {
							absent(t, root, name)
							moved = true
							return errors.New("later edit fault")
						}
						if scenario == "rollback-failure" && phase == "rollback" && current == name {
							return errors.New("recovery fault")
						}
						return nil
					}})
					if err == nil || !moved {
						t.Fatal("later deletion fault was not exercised")
					}
					if scenario == "rollback-failure" {
						if !strings.Contains(err.Error(), "rollback incomplete") {
							t.Fatal(err)
						}
						found := false
						entries, e := os.ReadDir(filepath.Join(root, transactionPath))
						if e != nil {
							t.Fatal(e)
						}
						for _, entry := range entries {
							if !strings.HasPrefix(entry.Name(), "original-") {
								continue
							}
							saved := filepath.Join(root, transactionPath, entry.Name())
							savedInfo, e := os.Stat(saved)
							if e != nil {
								t.Fatal(e)
							}
							if os.SameFile(info, savedInfo) {
								found = true
								if stringMustRead(t, saved) != old || correction14ACL(t, saved) != acl {
									t.Fatal("original backup lost")
								}
							}
						}
						if !found {
							t.Fatal("recoverable original absent")
						}
						return
					}
					if !matches(before, treeAt(t, root)) {
						t.Fatal("rollback did not restore full inventory")
					}
					assertCorrection14NoResidue(t, root)
				} else {
					if _, err = p.Apply(); err != nil {
						t.Fatal(err)
					}
					assertCorrection14Applied(t, root, p)
					current, err := Prepare(opts)
					if err != nil || !current.Report.Current {
						t.Fatalf("current rerun: %v", err)
					}
					if scenario == "metadata-delete" {
						absent(t, root, name)
						return
					}
				}
			}
			currentInfo, err := os.Stat(filename)
			if err != nil || !os.SameFile(info, currentInfo) || read(t, root, name) != old || correction14ACL(t, filename) != acl {
				t.Fatalf("original inode/bytes/ACL changed: %v", err)
			}
			t.Logf("nonroot uid=%d: %s retained original inode, bytes, mode000 and ACL", os.Getuid(), scenario)
		})
	}
}

func stringMustRead(t *testing.T, filename string) string {
	t.Helper()
	body, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestCorrection14PlatformAnchorSpelling(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS fixed filesystem anchors")
	}
	for _, name := range []string{"/var", "/tmp", "/etc"} {
		if err := validateSelectedPath(name); err != nil {
			t.Fatalf("ordinary platform anchor %s: %v", name, err)
		}
	}
}

func TestNestedLicenseLikeFilesRemainOrdinaryConversionInputs(t *testing.T) {
	root := t.TempDir()
	put(t, root, ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit","skills":["skills/x"]}`+"\n", 0o644)
	put(t, root, "skills/x/SKILL.md", "# Check\n", 0o644)
	put(t, root, "skills/x/helper.sh", "#!/bin/sh\nexit 0\n", 0o755)
	names := []string{"skills/x/licenses.md", "skills/x/license_check.py", "skills/x/licensing.md", "tools/license_check.py"}
	const original = "# Read `.tessl/plugins/upstream/orbit/skills/x/helper.sh`.\n"
	const rewritten = "# Read `skills/x/helper.sh`.\n"
	for _, name := range names {
		put(t, root, name, original, 0o644)
	}
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		report, err := Convert(Options{PackageRoot: root, Repository: "https://github.com/destination/nebula", DryRun: dry})
		if err != nil || report.Wrote != !dry || len(report.Blockers) != 0 {
			t.Fatalf("dry=%v: %+v, %v", dry, report, err)
		}
		for _, name := range names {
			want := rewritten
			if dry {
				want = original
			}
			if got := read(t, root, name); got != want {
				t.Fatalf("dry=%v %s = %q; want %q", dry, name, got, want)
			}
		}
		if dry && !matches(before, treeAt(t, root)) {
			t.Fatal("dry-run changed source")
		}
	}
}

func TestDistributionNoticeKeepsHistoricalNestedAndNoticeMatching(t *testing.T) {
	for _, tc := range []struct {
		name   string
		notice bool
	}{
		{"LICENSEfoo", false}, {"UNLICENSEfoo", false}, {"license_check.py", false}, {"COPYING-extra", true}, {"LICENSE", true},
		{"LICENSE-MIT", true}, {"LICENSE.APACHE", true}, {"LICENCE-extra", true}, {"UNLICENSE-extra", true},
		{"skills/x/LICENSE", true}, {"skills/x/LICENSE.md", true}, {"skills/x/LICENSE-MIT", true},
		{"skills/x/licenses.md", false}, {"skills/x/license_check.py", false}, {"skills/x/licensing.md", false},
		{"NOTICE", true}, {"NOTICE.md", true}, {"NOTICE-extra", true}, {"notices.md", false},
		{"COPYRIGHT-extra", true}, {"AUTHORS.md", true}, {"authors_extra.md", false},
		{"nested/NOTICE", true}, {"nested/notices.md", false}, {"nested/COPYRIGHT.md", true}, {"nested/AUTHORS-extra", true},
	} {
		got, err := distributionNotice(tc.name, ".", func(string) (fs.FileMode, error) { return 0o644, nil })
		if err != nil || got != tc.notice {
			t.Errorf("notice(%q) = %v, %v; want %v", tc.name, got, err, tc.notice)
		}
	}
}

func TestSourcePackageRootLicenseBoundary(t *testing.T) {
	for _, selected := range []string{".", "plugins/orbit"} {
		for _, name := range []string{"LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "LICENCE.md", "LICENCE.txt", "COPYING", "COPYING.md", "COPYING.txt", "UNLICENSE", "UNLICENSE.md", "UNLICENSE.txt"} {
			t.Run(selected+"/"+name, func(t *testing.T) {
				root := t.TempDir()
				if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
				put(t, root, filepath.Join(selected, ".tessl-plugin/plugin.json"), `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit","repository":"https://github.com/upstream/orbit","skills":["skills/x"]}`+"\n", 0o644)
				put(t, root, filepath.Join(selected, "skills/x/SKILL.md"), "# Check\n", 0o644)
				const original = "Original notice.\x00\r\n"
				put(t, root, filepath.Join(selected, name), original, 0o644)
				before := treeAt(t, root)
				packageRoot := filepath.Join(root, selected)
				ordinary, err := tesslplugin.Convert(tesslplugin.Options{PackageRoot: packageRoot, DryRun: true})
				if err != nil || !slices.Contains(ordinary.PublishedFiles, name) {
					t.Fatalf("default inventory: %+v, %v", ordinary, err)
				}
				for _, dry := range []bool{true, false} {
					clean, err := Convert(Options{PackageRoot: packageRoot, Repository: "https://github.com/destination/nebula", DryRun: dry})
					if selected == "." {
						if err != nil || !slices.Contains(clean.PublishedFiles, name) {
							t.Fatalf("clean inventory: %+v, %v", clean, err)
						}
					} else if err == nil || clean.Wrote || len(clean.Blockers) != 1 || clean.Blockers[0].Path != selected+"/"+name || !matches(before, treeAt(t, root)) {
						t.Fatalf("unpackaged source notice was not refused without writes: %+v, %v", clean, err)
					}
					if got := read(t, root, filepath.Join(selected, name)); got != original {
						t.Fatalf("notice changed: %q", got)
					}
				}
			})
		}
	}
}

func TestRuntimeScopedMarkdownPathRewriting(t *testing.T) {
	const plugin = "plugins/orbit/"
	const rule = "rules/context.md"
	const ruleBody = "---\nalwaysApply: true\n---\n# Context\n"
	const incomplete = ` is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration`

	addRule := func(t *testing.T, root string) {
		t.Helper()
		put(t, root, plugin+".tessl-plugin/plugin.json",
			`{"name":"upstream/orbit","version":"2.3.4","skills":["skills/inspect","skills/check"],"rules":{"context":{"rules":"rules/context.md"}}}`, 0o644)
		put(t, root, plugin+rule, ruleBody, 0o644)
	}

	// A runtime-scoped templates/ Markdown must rebase, preserve identity, and preserve padding.
	t.Run("templates-rebase", func(t *testing.T) {
		root, opts := fixture(t)
		addRule(t, root)
		const doc = plugin + "skills/check/templates/README.md"
		const docBefore = "Read `" + rule + "`.\n\nIdentity: `" + plugin + rule + "`.\n\nPadded: `` " + rule + " ``.\n"
		const docAfter = "Read `" + plugin + rule + "`.\n\nIdentity: `" + plugin + rule + "`.\n\nPadded: `` " + plugin + rule + " ``.\n"
		put(t, root, doc, docBefore, 0o644)
		treeBefore := treeAt(t, root)
		opts.DryRun = true
		preview, err := Convert(opts)
		if err != nil || preview.Wrote || !matches(treeBefore, treeAt(t, root)) {
			t.Fatalf("preview must succeed without writes: %+v, %v", preview.Blockers, err)
		}
		found := slices.ContainsFunc(preview.Changes, func(c Change) bool {
			return c.Path == doc && c.Before == docBefore && c.After == docAfter
		})
		if !found {
			t.Fatal("preview did not schedule the expected runtime Markdown rebase")
		}
		opts.DryRun = false
		applied, err := Convert(opts)
		if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
			t.Fatalf("apply did not match preview: %+v, %v", applied.Blockers, err)
		}
		if read(t, root, doc) != docAfter {
			t.Fatal("applied file differs from expected bytes")
		}
	})

	// A *_TEMPLATE.md suffix (distinct semanticScope branch) must also route through the Markdown resolver.
	t.Run("template-suffix-rebase", func(t *testing.T) {
		root, opts := fixture(t)
		addRule(t, root)
		const doc = plugin + "skills/check/INSTALL_TEMPLATE.md"
		const docBefore = "Run `" + rule + "`.\n"
		const docAfter = "Run `" + plugin + rule + "`.\n"
		put(t, root, doc, docBefore, 0o644)
		treeBefore := treeAt(t, root)
		opts.DryRun = true
		preview, err := Convert(opts)
		if err != nil || preview.Wrote || !matches(treeBefore, treeAt(t, root)) {
			t.Fatalf("preview must succeed without writes: %+v, %v", preview.Blockers, err)
		}
		if !slices.ContainsFunc(preview.Changes, func(c Change) bool {
			return c.Path == doc && c.After == docAfter
		}) {
			t.Fatal("preview did not schedule the expected template-suffix rebase")
		}
		opts.DryRun = false
		applied, err := Convert(opts)
		if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
			t.Fatalf("apply did not match preview: %+v, %v", applied.Blockers, err)
		}
	})

	// A missing owned path in runtime Markdown must refuse before any write in both preview and apply.
	t.Run("missing-refuses", func(t *testing.T) {
		root, opts := fixture(t)
		addRule(t, root)
		const doc = plugin + "skills/check/templates/README.md"
		const missing = ".tessl/plugins/upstream/orbit/rules/missing.md"
		put(t, root, doc, "Read `"+missing+"`.\n", 0o644)
		treeBefore := treeAt(t, root)
		want := []Blocker{{Path: doc, Reason: "owned reference" + incomplete}}
		for _, dry := range []bool{true, false} {
			opts.DryRun = dry
			report, err := Convert(opts)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || !reflect.DeepEqual(blockerReasons(report.Blockers), want) || len(report.Blockers[0].Lines) != 1 {
				t.Fatalf("dry=%t: expected exact path refusal, got %+v, %v", dry, report.Blockers, err)
			}
			if report.Wrote || !matches(treeBefore, treeAt(t, root)) {
				t.Fatalf("dry=%t: refusal wrote state", dry)
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
		}
	})
}

func TestSourceRootPrefixFilesAreOrdinaryInputs(t *testing.T) {
	for _, selected := range []string{".", "plugins/orbit"} {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		put(t, root, filepath.Join(selected, ".tessl-plugin/plugin.json"), `{"name":"upstream/orbit","version":"2.3.4","description":"Orbit","repository":"https://github.com/upstream/orbit","skills":["skills/x"]}`+"\n", 0o644)
		put(t, root, filepath.Join(selected, "skills/x/SKILL.md"), "# Check\n", 0o644)
		put(t, root, filepath.Join(selected, "skills/x/helper.sh"), "#!/bin/sh\nexit 0\n", 0o755)
		for _, name := range []string{"LICENSEfoo", "UNLICENSEfoo"} {
			put(t, root, filepath.Join(selected, name), "# Read `.tessl/plugins/upstream/orbit/skills/x/helper.sh`.\n", 0o644)
		}
		ordinary, err := tesslplugin.Convert(tesslplugin.Options{PackageRoot: filepath.Join(root, selected), DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"LICENSEfoo", "UNLICENSEfoo"} {
			if slices.Contains(ordinary.PublishedFiles, name) {
				t.Fatalf("default implicitly selected %s", name)
			}
		}
		clean, err := Convert(Options{PackageRoot: filepath.Join(root, selected), Repository: "https://github.com/destination/nebula"})
		if err != nil || !clean.Wrote {
			t.Fatalf("ordinary conversion: %+v, %v", clean, err)
		}
		for _, name := range []string{"LICENSEfoo", "UNLICENSEfoo"} {
			if got := read(t, root, filepath.Join(selected, name)); got != "# Read `"+strings.TrimPrefix(selected+"/", "./")+"skills/x/helper.sh`.\n" {
				t.Fatalf("ordinary %s: %q", name, got)
			}
			if slices.Contains(clean.PublishedFiles, strings.TrimPrefix(selected+"/", "./")+name) {
				t.Fatalf("clean implicitly selected %s", name)
			}
		}
	}
}

// Compare the first blocker reason and ordering independently of presentation.
func blockerReasons(blockers []Blocker) []Blocker {
	projected := make([]Blocker, len(blockers))
	for i, blocker := range blockers {
		projected[i] = Blocker{Path: blocker.Path, Reason: blocker.Reason}
	}
	return projected
}

func TestProducerModesPreserveEvals(t *testing.T) {
	for _, mode := range []string{"default", "--acr-only"} {
		t.Run(mode, func(t *testing.T) {
			root, options := fixture(t)
			packageDir := options.PackageRoot
			suite := "evals"
			if mode == "--acr-only" {
				suite = "Evals"
			}
			files := map[string]string{
				suite + "/README.md":       "Local scenarios\n",
				suite + "/a/task.md":       "Read [the data](skills/check/data.txt).\r\n",
				suite + "/a/criteria.json": `{"context":"local","type":"weighted_checklist","checklist":[{"name":"a","description":"A","max_score":1}]}`,
			}
			for name, body := range files {
				put(t, options.PackageRoot, name, body, 0644)
			}
			_, lookup := os.Stat(filepath.Join(packageDir, "evals"))
			if lookup != nil && !errors.Is(lookup, os.ErrNotExist) {
				t.Fatal(lookup)
			}
			if mode == "default" {
				if _, err := tesslplugin.Convert(tesslplugin.Options{PackageRoot: options.PackageRoot, Repository: "https://github.com/upstream/orbit"}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := Convert(options); err != nil {
					t.Fatal(err)
				}
				packageDir = root
			}
			manifestPath := filepath.Join(packageDir, manifest.Filename)
			text, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "default" {
				// Preview the optional custom path with a v5-capable CLI.
				edited := regexp.MustCompile(`(?m)^schemaVersion: \d+$`).ReplaceAllString(string(text), "schemaVersion: 5\nevals: plugins/orbit/evals")
				if err := os.WriteFile(manifestPath, []byte(edited), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, err = eval.Execute(cli.Invocation{ProjectDirectory: packageDir, ValidationPath: ".", EvalRepeats: 3})
			if lookup == nil && err != nil {
				t.Fatalf("preview from the output root: %v", err)
			}
			if lookup != nil {
				if err == nil || !strings.Contains(err.Error(), "add at least one scenario") {
					t.Fatalf("expected missing suite: %v", err)
				}
				files[suite+"/a/task.md"] = "Read [the data](plugins/orbit/skills/check/data.txt).\r\n"
			}
			for name, body := range files {
				if got := read(t, options.PackageRoot, name); got != body {
					t.Errorf("%s changed to %q", name, got)
				}
			}
		})
	}
}

func TestPreviewNamesChangesAndReceiptRepository(t *testing.T) {
	_, opts := fixture(t)
	opts.DryRun = true
	r, err := Convert(opts)
	if err != nil {
		t.Fatal(err)
	}
	text := FormatText(r)
	if !strings.Contains(text, "Would create "+ReceiptPath) || strings.Contains(text, "+++ b/"+ReceiptPath) || !strings.Contains(text, "Package inventory:") {
		t.Error(text)
	}
	opts.DryRun = false
	if _, err := Convert(opts); err != nil {
		t.Fatal(err)
	}
	opts.Repository = "https://github.com/example/changed"
	_, err = Convert(opts)
	var refusal *Error
	if !errors.As(err, &refusal) || !strings.Contains(refusal.TextReason, "--repository https://github.com/destination/nebula") || !strings.Contains(refusal.TextReason, opts.Repository) {
		t.Fatalf("changed repository: %v", err)
	}
}
