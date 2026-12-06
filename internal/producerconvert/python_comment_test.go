package producerconvert

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPythonCommentPublicationProofs(t *testing.T) {
	testPythonDescriptivePublicationProofs(t, "# See skills/alpha\n", "# See packages/orbit/skills/alpha/\n")
}

func TestPythonDocstringPublicationProofs(t *testing.T) {
	testPythonDescriptivePublicationProofs(t,
		"def describe():\n    \"\"\"See skills/alpha for details.\"\"\"\n",
		"def describe():\n    \"\"\"See packages/orbit/skills/alpha/ for details.\"\"\"\n")
}

func testPythonDescriptivePublicationProofs(t *testing.T, original, revised string) {
	t.Helper()
	const selected = "packages/orbit"
	const entrypoint = selected + "/skills/alpha/SKILL.md"
	const source = selected + "/skills/beta/sample.py"
	for _, name := range []string{entrypoint, source} {
		for _, phase := range []string{"before apply", "commit"} {
			t.Run(name+"/"+phase, func(t *testing.T) {
				root := t.TempDir()
				t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
				t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
				t.Setenv("GIT_CONFIG_COUNT", "0")
				producerGit(t, root, "init", "-q", "--template=")
				put(t, root, ".gitignore", "/"+name+"\n", 0o644)
				options := Options{PackageRoot: filepath.Join(root, selected), Repository: "https://github.com/destination/nebula"}
				put(t, root, selected+"/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"1.2.3","skills":["skills/alpha","skills/beta"]}`, 0o644)
				put(t, root, entrypoint, "# Alpha\n", 0o644)
				put(t, root, selected+"/skills/beta/SKILL.md", "# Beta\n", 0o644)
				put(t, root, source, original, 0o644)
				producerGit(t, root, "add", "-f", "--", name)

				plan, err := Prepare(options)
				if err != nil {
					t.Fatal(err)
				}
				before := treeAt(t, root)
				drop := func() { producerGit(t, root, "rm", "--cached", "-f", "--", name) }
				var report Report
				if phase == "before apply" {
					drop()
					report, err = plan.Apply()
				} else {
					report, err = plan.apply(transactionHooks{Before: func(at, _ string) error {
						if at == phase {
							if got := read(t, root, source); got != revised {
								t.Errorf("precommit hook saw %q, want the applied file %q", got, revised)
							}
							if _, err := os.Lstat(filepath.Join(root, ReceiptPath)); err != nil {
								t.Errorf("precommit hook did not see the applied receipt: %v", err)
							}
							drop()
						}
						return nil
					}})
				}
				var failure *Error
				if report.Wrote || !errors.As(err, &failure) || failure.Code != "source_changed" || failure.Path != name {
					t.Fatalf("want a publication refusal for %s, got wrote=%v, %v", name, report.Wrote, err)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatal("publication refusal did not preserve the checkout")
				}
				for _, artifact := range []string{ReceiptPath, transactionPath} {
					if _, err := os.Lstat(filepath.Join(root, artifact)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("expected no %s after publication refusal, got %v", artifact, err)
					}
				}
				if got := producerGit(t, root, "ls-files", "--", name); got != "" {
					t.Fatalf("conversion unexpectedly restored the index entry %q", got)
				}
			})
		}
	}
}
