package cli

import (
	"bytes"
	"encoding/json"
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
		{"remove", "--force"}, {"remove", "--replace-edited"}, {"setup", "--replace-edited=true"}, {"setup", "--project=elsewhere"}, {"setup", "--force=true"},
		{"setup", "--agent", "all"}, {"unknown"},
	} {
		var stdout, stderr bytes.Buffer
		runner := New(&stdout, &stderr, nil, Build{Version: "1.2.3"})
		if exit := runner.Run(t.Context(), append([]string{"skill"}, args...)); exit != ExitUsage || stdout.Len() != 0 {
			t.Errorf("skill %v exit=%d, stdout=%q, stderr=%q", args, exit, &stdout, &stderr)
		}
	}
}

func TestSkillBogusSubcommandDiagnostics(t *testing.T) {
	usage := commandSpecs[CommandSkill].usage

	var humanStdout, humanStderr bytes.Buffer
	if exit := New(&humanStdout, &humanStderr, nil, Build{Version: "1.2.3"}).Run(t.Context(), []string{"skill", "bogus"}); exit != ExitUsage || humanStdout.Len() != 0 {
		t.Fatalf("human exit=%d, stdout=%q, stderr=%q", exit, &humanStdout, &humanStderr)
	}
	wantHuman := "unsupported skill subcommand \"bogus\"\nusage: " + usage
	if !strings.Contains(humanStderr.String(), wantHuman) {
		t.Fatalf("human stderr = %q, want substring %q", humanStderr.String(), wantHuman)
	}

	var jsonStdout, jsonStderr bytes.Buffer
	if exit := New(&jsonStdout, &jsonStderr, nil, Build{Version: "1.2.3"}).Run(t.Context(), []string{"skill", "bogus", "--json"}); exit != ExitUsage || jsonStdout.Len() != 0 {
		t.Fatalf("json exit=%d, stdout=%q, stderr=%q", exit, &jsonStdout, &jsonStderr)
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(jsonStderr.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal json stderr %q: %v", jsonStderr.String(), err)
	}
	wantJSON := "unsupported skill subcommand \"bogus\"; usage: " + usage
	if envelope.OK || envelope.Error.Code != "usage" || envelope.Error.Message != wantJSON {
		t.Fatalf("json envelope = %+v, want ok=false, code=usage, message=%q", envelope, wantJSON)
	}
}
