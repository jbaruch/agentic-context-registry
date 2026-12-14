package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Both spellings are built from escapes so editors and file systems cannot
// rewrite the fixture.
const (
	composedNaive   = "skills/advocate/na\u00efve.py"
	decomposedNaive = "skills/advocate/nai\u0308ve.py"
)

func TestDistinctUnicodeNamesComeOnlyFromGit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires normalization-sensitive Linux filesystem")
	}
	for _, bothTracked := range []bool{false, true} {
		t.Run(fmt.Sprintf("both-tracked-%t", bothTracked), func(t *testing.T) {
			repo, root := packageRepository(t, false)
			writeHostileFile(t, root, composedNaive, "composed\n")
			want := []string{manifest.Filename, "guidance.md", "skills/advocate/SKILL.md", composedNaive}
			if bothTracked {
				writeHostileFile(t, root, decomposedNaive, "decomposed\n")
			} else {
				writeHostileFile(t, root, ".gitignore", decomposedNaive+"\n")
			}
			tagPackage(t, repo)
			if !bothTracked {
				if err := os.Symlink("absent", filepath.Join(root, decomposedNaive)); err != nil {
					t.Fatal(err)
				}
				assertInventoryArchive(t, repo, root, want)
				return
			}
			list, err := PackageListing(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			_, _, loadErr := manifest.LoadListed(root, list)
			_, prepareErr := NewBuilder("test").Prepare(context.Background(), root)
			wantMessage := fmt.Sprintf("distribution path %q occupies %q, which conflicts with %q under canonical normalization and Unicode full case folding (including file/directory occupancy); rename the conflicting or unsafe source path and update its declarations before retrying", composedNaive, composedNaive, decomposedNaive)
			for _, err := range []error{loadErr, prepareErr} {
				var failure *manifest.ValidationErrors
				if !errors.As(err, &failure) || len(failure.Issues) != 1 || failure.Issues[0].Code != manifest.CodeInvalidPath || failure.Issues[0].Field != composedNaive || failure.Issues[0].Message != wantMessage {
					t.Fatalf("tracked Unicode collision refusal = %v; want invalid_path at %q: %s", err, composedNaive, wantMessage)
				}
			}
		})
	}
}

func TestMacOSRefusesMismatchedDeclarations(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires macOS filesystem spelling behavior")
	}
	for _, kind := range []string{"rule", "skill"} {
		t.Run(kind, func(t *testing.T) {
			repo, root := packageRepository(t, false)
			runTestGit(t, repo, "config", "core.precomposeunicode", "true")
			rule, skill := "r\u00e9sum\u00e9[1].md", "skills/caf\u00e9[1]"
			declared, stored := "re\u0301sume\u0301[1].md", rule
			if kind == "rule" {
				rule = declared
			} else {
				declared, stored = "skills/cafe\u0301[1]", skill
				skill = declared
			}
			body := strings.ReplaceAll(skillManifestYAML(rule), "skills/advocate", skill)
			writeHostileFile(t, root, manifest.Filename, body)
			writeHostileFile(t, root, rule, "# Rule\n")
			writeHostileFile(t, root, skill+"/SKILL.md", "---\nname: cafe\ndescription: Cafe.\n---\n# Cafe\n")
			tagPackage(t, repo)
			listedPackage(t, root) // Local aliases can validate despite incompatible declarations.
			_, err := NewBuilder("test").Prepare(context.Background(), root)
			assertSpellingRefusal(t, err, declared, stored)

			body = strings.ReplaceAll(body, declared, stored)
			writeHostileFile(t, root, manifest.Filename, body)
			tagPackage(t, repo)
			prepared, err := NewBuilder("test").Prepare(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			if got := tarFileContent(t, prepared.Assets.Archive.Bytes, "plugin-1.2.3/"+manifest.Filename); !bytes.Equal(got, []byte(body)) {
				t.Fatal("publication changed the corrected committed manifest")
			}
		})
	}
}

func TestCorrectUnicodeDeclarationsExtractAndValidate(t *testing.T) {
	for _, nfd := range []bool{false, true} {
		t.Run(fmt.Sprintf("nfd-%t", nfd), func(t *testing.T) {
			if nfd && runtime.GOOS != "linux" {
				t.Skip("requires Git to retain distinct NFD bytes on Linux")
			}
			repo, root := packageRepository(t, false)
			rule, skill := "r\u00e9sum\u00e9[1].md", "skills/caf\u00e9[1]"
			if nfd {
				rule, skill = "re\u0301sume\u0301[1].md", "skills/cafe\u0301[1]"
			}
			body := strings.ReplaceAll(skillManifestYAML(rule), "skills/advocate", skill)
			writeHostileFile(t, root, manifest.Filename, body)
			writeHostileFile(t, root, rule, "# Rule\n")
			writeHostileFile(t, root, skill+"/SKILL.md", "---\nname: cafe\ndescription: Cafe.\n---\n# Cafe\n")
			tagPackage(t, repo)
			prepared, err := NewBuilder("test").Prepare(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			destination := t.TempDir()
			if err := dependency.ExtractPackageArchive(prepared.Assets.Archive.Bytes, destination); err != nil {
				t.Fatal(err)
			}
			if _, err := manifest.Load(destination); err != nil {
				t.Fatalf("consumer validation: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(destination, manifest.Filename))
			if err != nil || !bytes.Equal(got, []byte(body)) {
				t.Fatalf("committed manifest changed: %+q, %v", got, err)
			}
		})
	}
}

func TestMacOSDiskSpellingDoesNotChangeGitInventory(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires macOS filesystem spelling behavior")
	}
	repo, root := packageRepository(t, false)
	runTestGit(t, repo, "config", "core.precomposeunicode", "true")
	runTestGit(t, repo, "config", "core.ignorecase", "true")
	// Declarations match Git's NFC records; disk aliases and support files may
	// use NFD. The application preserves Git's names without folding them.
	skillRoot := "skills/caf\u00e9[1]"
	rule := "r\u00e9sum\u00e9[1].md"
	body := strings.ReplaceAll(skillManifestYAML(rule), "skills/advocate", skillRoot)
	writeHostileFile(t, root, manifest.Filename, body)
	writeHostileFile(t, root, rule, "# Rule\n")
	writeHostileFile(t, root, skillRoot+"/SKILL.md", "---\nname: cafe\ndescription: Cafe.\n---\n# Cafe\n")
	writeHostileFile(t, root, skillRoot+"/nai\u0308ve.py", "unicode\n")
	writeHostileFile(t, root, skillRoot+"/Mixed.py", "case rename\n")
	tagPackage(t, repo)
	if err := os.Rename(filepath.Join(root, skillRoot, "Mixed.py"), filepath.Join(root, skillRoot, "mixed.py")); err != nil {
		t.Fatal(err)
	}
	if status := gitBytes(t, root, "status", "--porcelain"); len(status) != 0 {
		t.Fatalf("case-only rename must be Git-clean: %s", status)
	}
	// Inventory from Git's literal selectors is the oracle for exact spelling.
	raw := gitBytes(t, root, "--literal-pathspecs", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", manifest.Filename, rule, skillRoot)
	want := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	if len(want) != 5 {
		t.Fatalf("native literal selection lost files: %+q", want)
	}
	assertInventoryArchive(t, repo, root, want)
}

func assertSpellingRefusal(t *testing.T, err error, declared, stored string) {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeUnpublishable {
		t.Fatalf("spelling mismatch = %v, want unpublishable_path", err)
	}
	for _, want := range []string{fmt.Sprintf("%+q", declared), fmt.Sprintf("%+q", stored), "correct the declaration", "agent-plugin.yaml", "commit and retag"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("spelling refusal %q lacks %q", err, want)
		}
	}
}
