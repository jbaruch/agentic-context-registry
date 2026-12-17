package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestSkillShow(t *testing.T) {
	want, err := os.ReadFile("testdata/skill-show.golden")
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	runner := New(&stdout, &stderr, nil, Build{Version: "1.2.3"})
	if exit := runner.Run(t.Context(), []string{"skill", "show"}); exit != ExitSuccess || stderr.Len() != 0 || !bytes.Equal(stdout.Bytes(), want) {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q, want golden output", exit, &stdout, &stderr)
	}
	stdout.Reset()
	if exit := runner.Run(t.Context(), []string{"skill", "show", "reference"}); exit != ExitSuccess || stderr.Len() != 0 {
		t.Fatalf("exit=%d, stderr=%q", exit, &stderr)
	}
	for _, leaf := range Leaves() {
		heading := "\n## acr " + leaf.String() + "\n"
		if strings.Count(stdout.String(), heading) != 1 {
			t.Errorf("reference needs one section for %q", leaf.String())
		}
	}
}

func TestSkillUsageRefusals(t *testing.T) {
	for _, args := range [][]string{
		{"show", "unknown"}, {"show", "--json"}, {"status", "--dry-run"},
		{"remove", "--force"}, {"setup", "--project=elsewhere"}, {"setup", "--force=true"},
		{"setup", "--agent", "all"}, {"unknown"},
	} {
		var stdout, stderr bytes.Buffer
		runner := New(&stdout, &stderr, nil, Build{Version: "1.2.3"})
		if exit := runner.Run(t.Context(), append([]string{"skill"}, args...)); exit != ExitUsage || stdout.Len() != 0 {
			t.Errorf("skill %v exit=%d, stdout=%q, stderr=%q", args, exit, &stdout, &stderr)
		}
	}
}
