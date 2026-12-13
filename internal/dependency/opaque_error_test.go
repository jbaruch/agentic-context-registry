package dependency

import (
	"strings"
	"testing"
)

func TestArchivePathOperandsAreBoundedSeparately(t *testing.T) {
	t.Parallel()
	_, _, err := archivePath(strings.Repeat("r", 1<<20)+"/file", strings.Repeat("s", 1<<20))
	want := `downloaded archive has multiple roots "` + strings.Repeat("s", 128) + `...[truncated]" and "` + strings.Repeat("r", 128) + `...[truncated]"; verify the downloaded archive and the source it was built from, then retry`
	if err == nil || err.Error() != want {
		t.Fatal("archive-controlled operands bypassed bounded rendering or lost recovery instructions")
	}
}
