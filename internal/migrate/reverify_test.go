package migrate

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestReverifyOrphanReportIsDeterministicAndPOSIX(t *testing.T) {
	t.Parallel()

	root := seedMaximalConsumer(t)
	fixtures := []struct {
		relative string
		content  string
	}{
		{relative: ".cursor/rules/tessl__rule__example__alpha__zeta.mdc", content: "# Zeta\n"},
		{relative: ".gemini/skills/tessl__alpha/references/guide.md", content: "guide\n"},
		{relative: ".openhands/skills/tessl-middle/SKILL.md", content: "# Middle\n"},
	}
	for _, fixture := range fixtures {
		writeFile(t, root, fixture.relative, []byte(fixture.content), 0o644)
	}

	first, err := json.Marshal(inventoryProject(t, root))
	if err != nil {
		t.Fatal(err)
	}
	secondReport := inventoryProject(t, root)
	second, err := json.Marshal(secondReport)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("orphan-bearing report is not deterministic\nfirst:  %s\nsecond: %s", first, second)
	}
	if bytes.Contains(first, []byte(root)) {
		t.Fatalf("orphan-bearing report leaked host root %q: %s", root, first)
	}
	for _, filename := range reportPaths(secondReport) {
		if filename == "" || strings.HasPrefix(filename, "/") || strings.Contains(filename, `\`) {
			t.Errorf("report path %q is not relative POSIX", filename)
		}
	}
	for index := 1; index < len(secondReport.Unmapped); index++ {
		previous := secondReport.Unmapped[index-1].Path + "\x00" + secondReport.Unmapped[index-1].Reason
		current := secondReport.Unmapped[index].Path + "\x00" + secondReport.Unmapped[index].Reason
		if current < previous {
			t.Errorf("unmapped paths are not sorted: %q precedes %q", previous, current)
		}
	}
}
