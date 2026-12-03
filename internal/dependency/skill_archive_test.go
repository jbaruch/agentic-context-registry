package dependency

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// The counters are inert metadata. The archive used on success contains only
// two tiny text files. A missing temp parent makes any staging attempt in the
// refusal cases observable as a different error, even if followed by cleanup.
func TestSkillArchiveBudgetGate(t *testing.T) {
	const descriptor = "show-me/SKILL.md"
	const support = "show-me/notes.txt"
	archive := testArchive(t, "repo", map[string]string{descriptor: skillDoc, support: "notes\n"})
	skill := manifest.SkillArtifact{ID: "show-me", Path: "show-me"}
	for _, tc := range []struct {
		name                  string
		stream, first, second int64
		refusal               string
	}{
		{"exact stream", maxExtractedBytes, 1, 2, ""},
		{"exact logical", 512, 1, maxExtractedBytes - 1, ""},
		{"stream one over", maxExtractedBytes + 1, 1, 2, "archive expands beyond"},
		{"logical one over", 512, maxExtractedBytes + 1, 0, "logical size budget"},
		{"cumulative logical one over", 512, maxExtractedBytes - 1, 2, "logical size budget"},
		{"negative effective size", 512, 1, -1, "logical size budget"},
		{"subtotal and maximum int64", 512, 5, math.MaxInt64, "logical size budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.refusal != "" {
				missing := filepath.Join(t.TempDir(), "missing")
				for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
					t.Setenv(key, missing)
				}
			}
			files := []skillArchiveEntry{{descriptor, tar.TypeReg, tc.first}, {support, tar.TypeReg, tc.second}}
			pkg, _, cleanup, err := stageSkillFiles(archive, skillSource, skill, files, tc.stream)
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) || pkg.Root != "" || cleanup != nil {
					t.Fatalf("budget refusal = %+v, %v; expected %q before staging", pkg, err, tc.refusal)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSkillArchiveStreamAccounting(t *testing.T) {
	t.Parallel()
	// Global and local PAX metadata, unselected regular payload, headers
	// and padding are all present in an ordinary, small GitHub-shaped archive.
	archive := paxArchive(t, "repo", true, map[string]string{"show-me/SKILL.md": skillDoc, "other/notes": strings.Repeat("abc", 431)}, map[string]bool{"other/notes": true})
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	// Additional zero padding is valid after tar EOF.
	raw = append(raw, make([]byte, 512)...)
	var padded bytes.Buffer
	writer := gzip.NewWriter(&padded)
	if _, err := writer.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var paths []string
	count, err := walkSkillArchive(padded.Bytes(), func(path string, _ *tar.Header, _ *tar.Reader) error { paths = append(paths, path); return nil })
	if err != nil || count != int64(len(raw)) || !slices.Equal(paths, []string{"other/notes", "show-me/SKILL.md"}) {
		t.Fatalf("walk = %v, %d, %v; want %d bytes", paths, count, err, len(raw))
	}
}

// Supply only the final reader result, as if the tar reader had already
// consumed the entries. No corrupt or oversized archive is needed.
func TestSkillArchiveFinalDrain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tail    io.Reader
		refusal string
	}{
		{"exact stream", strings.NewReader(""), ""},
		{"one additional padding byte", strings.NewReader("\x00"), "archive expands beyond"},
		{"checksum error", iotest.ErrReader(gzip.ErrChecksum), "checksum"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit := &io.LimitedReader{R: tc.tail, N: 1}
			err := finishArchiveStream(limit, "skill")
			if tc.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("final drain = %v, want %s", err, tc.refusal)
			}
			if tc.name == "checksum error" && !errors.Is(err, gzip.ErrChecksum) {
				t.Errorf("lost gzip integrity failure: %v", err)
			}
		})
	}
}

func TestSkillArchiveSelection(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		refusal string
	}{
		{"root only", map[string]string{"SKILL.md": skillDoc}, "missing"},
		{"wrong case", map[string]string{"Show-Me/SKILL.md": skillDoc}, "missing"},
		{"wrong filename", map[string]string{"show-me/skill.md": skillDoc}, "missing"},
		{"ambiguous before frontmatter", map[string]string{"a/show-me/SKILL.md": "# draft\n", "b/show-me/SKILL.md": skillDoc}, "multiple skill directories"},
		{"implied descriptor directory", map[string]string{"a/show-me/SKILL.md/notes": "draft", "b/show-me/SKILL.md": skillDoc}, "multiple skill directories"},
		{"name mismatch", map[string]string{"show-me/SKILL.md": "---\nname: other\ndescription: Example\n---\n"}, "must declare"},
		{"blank description", map[string]string{"show-me/SKILL.md": "---\nname: show-me\ndescription: ' '\n---\n"}, "must declare"},
		{"description type", map[string]string{"show-me/SKILL.md": "---\nname: show-me\ndescription: 123\n---\n"}, "must declare"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pkg, _, cleanup, err := materializeSkillArchive(testArchive(t, "repo", tc.files), skillSource, "show-me")
			if err == nil || !strings.Contains(err.Error(), tc.refusal) || pkg.Root != "" || cleanup != nil {
				t.Fatalf("selection = %+v, %v; expected %q", pkg, err, tc.refusal)
			}
		})
	}
}

func TestSkillArchiveInventoryScope(t *testing.T) {
	t.Parallel()
	const dir = "café/skills/show-me"
	const descriptor = dir + "/SKILL.md"
	for _, tc := range []struct {
		name  string
		extra []skillArchiveEntry
		valid bool
	}{
		{"ancestor directory", []skillArchiveEntry{{"café", tar.TypeDir, 0}}, true},
		{"outside link irrelevant", []skillArchiveEntry{{"café/other", tar.TypeSymlink, 0}}, true},
		{"outside aliases irrelevant", []skillArchiveEntry{{"other/A", tar.TypeReg, 0}, {"other/a", tar.TypeReg, 0}}, true},
		{"duplicate descriptor", []skillArchiveEntry{{descriptor, tar.TypeReg, 0}}, false},
		{"duplicate ancestor", []skillArchiveEntry{{"café", tar.TypeDir, 0}, {"café", tar.TypeDir, 0}}, false},
		{"file at ancestor", []skillArchiveEntry{{"café/skills", tar.TypeReg, 0}}, false},
		{"link at ancestor", []skillArchiveEntry{{"café/skills", tar.TypeSymlink, 0}}, false},
		{"hardlink in skill", []skillArchiveEntry{{dir + "/notes", tar.TypeLink, 0}}, false},
		{"special file in skill", []skillArchiveEntry{{dir + "/notes", tar.TypeFifo, 0}}, false},
		{"case alias at boundary", []skillArchiveEntry{{"café/Skills/other/notes", tar.TypeReg, 0}}, false},
		{"normalized alias at boundary", []skillArchiveEntry{{"cafe\u0301/other", tar.TypeDir, 0}}, false},
		{"case alias in skill", []skillArchiveEntry{{dir + "/skill.md", tar.TypeReg, 0}}, false},
		{"file directory conflict", []skillArchiveEntry{{dir + "/notes/details", tar.TypeReg, 0}, {dir + "/notes", tar.TypeReg, 0}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := append([]skillArchiveEntry{{descriptor, tar.TypeReg, 4}}, tc.extra...)
			for range 2 {
				files, err := selectedSkillFiles(entries, dir)
				if tc.valid && (err != nil || len(files) != 1 || files[0].path != descriptor) || !tc.valid && err == nil {
					t.Fatalf("selection = %+v, %v", files, err)
				}
				slices.Reverse(entries)
			}
		})
	}
}

func TestSkillArchiveHashChanges(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"path", "mode", "bytes"} {
		t.Run(change, func(t *testing.T) {
			files := skillFiles()
			key := skillDir + "/scripts/example"
			switch change {
			case "path":
				for name, file := range files {
					if strings.HasPrefix(name, skillDir+"/") {
						delete(files, name)
						files["moved/show-me"+strings.TrimPrefix(name, skillDir)] = file
					}
				}
			case "mode":
				files[key] = modeFile{"example only\n", 0o644}
			case "bytes":
				files[key] = modeFile{"example text\n", 0o711}
			}
			_, digest, cleanup, err := materializeSkillArchive(modeArchive(t, "repo", files), skillSource, "show-me")
			if err != nil {
				t.Fatal(err)
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
			if digest == skillHash || !contentHashPattern.MatchString(digest) {
				t.Fatalf("changed %s digest = %q", change, digest)
			}
		})
	}
}

func TestPublicSkillRejectsInvalidReplayBeforeIO(t *testing.T) {
	resolver := NewResolver(nil)
	base := LockedDependency{Source: skillSource, Requested: skillCommit, Commit: skillCommit, Kind: ResolutionCommit, ContentHash: skillHash}
	for _, change := range []func(*LockedDependency){
		func(l *LockedDependency) { l.Source = "skills-sh:Example/collection#show-me" },
		func(l *LockedDependency) { l.Source = "skills-sh:example/collection" },
		func(l *LockedDependency) { l.Requested = strings.Repeat("b", 40) },
		func(l *LockedDependency) { l.Commit = "aaaaaaa" },
		func(l *LockedDependency) { l.ContentHash = "sha256:short" },
		func(l *LockedDependency) { l.PackageVersion = "1.0.0" },
	} {
		lock := base
		change(&lock)
		pkg, cleanup, err := resolver.MaterializeLocked(context.Background(), lock)
		if err == nil || strings.Contains(err.Error(), "transport unavailable") || pkg.Root != "" || cleanup != nil {
			t.Fatalf("invalid replay = %+v, %v", pkg, err)
		}
	}
}

func TestSkillArchiveOriginalNames(t *testing.T) {
	for _, name := range []string{
		"./repo/file", "repo//file", "repo/a/../file", "/repo/file",
		"repo/file/", "repo/back\\slash", "C:/repo/file", "repo/skills/D:/file",
	} {
		// Only inspect the logical header. No archive or filesystem entry is created.
		if _, _, err := skillArchivePath(&tar.Header{Name: name, Typeflag: tar.TypeReg}); err == nil {
			t.Errorf("accepted noncanonical regular file %q", name)
		}
	}
	root, relative, err := skillArchivePath(&tar.Header{Name: "repo/skills/", Typeflag: tar.TypeDir})
	if err != nil || root != "repo" || relative != "skills" {
		t.Fatalf("directory = %q, %q, %v", root, relative, err)
	}
}

func TestSkillArchiveSiblingSelection(t *testing.T) {
	t.Parallel()
	const siblingSource = "skills-sh:example/collection#other"
	pkg, hash, cleanup, err := materializeSkillArchive(modeArchive(t, "repo", skillFiles()), siblingSource, "other")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	}()
	want := []manifest.SkillArtifact{{ID: "other", Path: "skills/other"}}
	if hash == skillHash || pkg.Manifest.Name != siblingSource || !slices.Equal(pkg.Manifest.Artifacts.Skills, want) {
		t.Fatalf("sibling package = %+v, digest %s", pkg, hash)
	}
	if _, err := os.Stat(filepath.Join(pkg.Root, filepath.FromSlash(skillDir))); !os.IsNotExist(err) {
		t.Fatalf("unselected sibling = %v", err)
	}
}
