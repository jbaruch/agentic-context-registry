//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/publishapp"
)

// Only the release lookup and pushed-tag probe leave the machine in a dry run.
type offlineTags struct {
	dependency.Remote
	dir string
}

func (offlineTags) LookupRelease(context.Context, dependency.Repository, string) (dependency.Release, bool, error) {
	return dependency.Release{}, false, nil
}

func (remote offlineTags) TagCommit(ctx context.Context, _ dependency.Repository, tag string) (string, bool, error) {
	id, err := gitOutput(ctx, remote.dir, "rev-parse", "--verify", "refs/tags/"+tag+"^{commit}")
	return strings.TrimSpace(string(id)), err == nil, err
}

func TestEvalResultsMatchTaggedPublish(t *testing.T) {
	dir := checkout(t, "skills/search/b")
	commitFixture(t, dir)
	bin := t.TempDir()
	write(t, bin, "claude", fakeCLI)
	input := cli.Invocation{EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	if _, err := runInstalled(t.Context(), input, dir, "fixture", filepath.Join(bin, "claude"), prepareClaude); err != nil {
		t.Fatal(err)
	}
	commitFixture(t, dir)
	body, err := os.ReadFile(filepath.Join(dir, "evals/results.json"))
	if err != nil {
		t.Fatal(err)
	}
	var results struct {
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(body, &results); err != nil || results.ContentHash == "" {
		t.Fatalf("results: %s (%v)", body, err)
	}

	publish := func(tag string) string {
		t.Helper()
		if _, err := gitOutput(t.Context(), dir, "-c", "tag.gpgSign=false", "tag", tag); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		app := publishapp.NewApplication(offlineTags{dir: dir}, "1.0.0")
		if code := cli.New(&out, &diag, app, cli.Build{Version: "1.0.0"}).Run(t.Context(), []string{"publish", dir, "--dry-run", "--json"}); code != 0 {
			t.Fatalf("publish: %s %s", out.String(), diag.String())
		}
		var envelope struct{ Result publishapp.Result }
		if err := json.Unmarshal(out.Bytes(), &envelope); err != nil || envelope.Result.ContentHash == "" {
			t.Fatalf("publish: %s (%v)", out.String(), err)
		}
		return envelope.Result.ContentHash
	}
	if got := publish("v1.2.3"); got != results.ContentHash {
		t.Fatalf("release %s, tested %s", got, results.ContentHash)
	}
	write(t, dir, "hooks/check.sh", "#!/bin/sh\necho changed\n")
	commitFixture(t, dir)
	if got := publish("1.2.3"); got == results.ContentHash {
		t.Fatalf("changed release retained %s", got)
	}
}
