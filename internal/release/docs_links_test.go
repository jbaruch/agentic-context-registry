package release

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

func TestDocumentationRelativeLinksAndAnchorsResolve(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")
	files := []string{filepath.Join(root, "README.md")}
	docs, err := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(docs)
	files = append(files, docs...)
	linkPattern := regexp.MustCompile(`!?\[[^]]*\]\(([^)[:space:]]+)(?:\s+"[^"]*")?\)`)

	for _, source := range files {
		content, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range linkPattern.FindAllStringSubmatch(string(content), -1) {
			target := match[1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			pathPart, anchor, _ := strings.Cut(target, "#")
			decoded, err := url.PathUnescape(pathPart)
			if err != nil {
				t.Errorf("%s has invalid escaped link %q: %v", source, target, err)
				continue
			}
			destination := source
			if decoded != "" {
				destination = filepath.Clean(filepath.Join(filepath.Dir(source), filepath.FromSlash(decoded)))
			}
			info, err := os.Stat(destination)
			if err != nil {
				t.Errorf("%s link %q does not resolve: %v", source, target, err)
				continue
			}
			if anchor == "" || info.IsDir() || !strings.EqualFold(filepath.Ext(destination), ".md") {
				continue
			}
			headings := markdownHeadingAnchors(t, destination)
			if !headings[anchor] {
				t.Errorf("%s link %q names absent anchor %q in %s", source, target, anchor, destination)
			}
		}
	}
}

func markdownHeadingAnchors(t *testing.T, filename string) map[string]bool {
	t.Helper()
	content, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]bool{}
	counts := map[string]int{}
	var fence byte
	fenceWidth := 0
	for _, line := range strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n") {
		if marker, width, bare := markdownFence(line); marker != 0 {
			switch {
			case fence == 0:
				fence = marker
				fenceWidth = width
			case marker == fence && width >= fenceWidth && bare:
				fence = 0
				fenceWidth = 0
			}
			continue
		}
		if fence != 0 {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			continue
		}
		title := strings.TrimSpace(strings.TrimLeft(line, "#"))
		if title == "" {
			continue
		}
		anchor := githubHeadingAnchor(title)
		if count := counts[anchor]; count != 0 {
			counts[anchor] = count + 1
			anchor += "-" + strconv.Itoa(count)
		} else {
			counts[anchor] = 1
		}
		result[anchor] = true
	}
	return result
}

func markdownFence(line string) (marker byte, width int, bare bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, false
	}
	marker = trimmed[0]
	for width < len(trimmed) && trimmed[width] == marker {
		width++
	}
	info := trimmed[width:]
	if width < 3 || marker == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, false
	}
	return marker, width, strings.Trim(info, " \t") == ""
}

func githubHeadingAnchor(title string) string {
	var anchor strings.Builder
	space := false
	for _, character := range strings.ToLower(title) {
		switch {
		case unicode.IsLetter(character) || unicode.IsDigit(character) || character == '-' || character == '_':
			if space && anchor.Len() != 0 {
				anchor.WriteByte('-')
			}
			space = false
			anchor.WriteRune(character)
		case unicode.IsSpace(character):
			space = true
		}
	}
	return anchor.String()
}

func TestMarkdownHeadingAnchorsSkipFencedRegions(t *testing.T) {
	t.Parallel()
	filename := filepath.Join(t.TempDir(), "headings.md")
	content := strings.Join([]string{
		"# Before",
		"````text",
		"# Inside backticks",
		"```",
		"# After a shorter run",
		"~~~~",
		"# After a different marker",
		"`````go",
		"# After an info string",
		"    `````",
		"# After an indented run",
		"   ````` \t",
		"# Between fences",
		"~~~text",
		"# Inside tildes",
		"~~~go",
		"# After a tilde info string",
		"~~~",
		"# After",
		"````text`example",
		"# After an invalid backtick opener",
		"~~~text`example",
		"# Inside tildes with a backtick info string",
		"~~~",
		"# End",
	}, "\r\n")
	if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	anchors := markdownHeadingAnchors(t, filename)
	want := []string{"before", "between-fences", "after", "after-an-invalid-backtick-opener", "end"}
	if len(anchors) != len(want) {
		t.Errorf("heading anchors = %v, want only %q", anchors, want)
	}
	for _, anchor := range want {
		if !anchors[anchor] {
			t.Errorf("missing heading anchor %q", anchor)
		}
	}
}
