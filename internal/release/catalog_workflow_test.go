package release

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebsiteCatalogPublication(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	workflow, err := os.ReadFile(filepath.Join(root, ".github/workflows/website.yml"))
	if err != nil {
		t.Fatal(err)
	}
	steps := parseWorkflowJobs(t, workflow, "website.yml").Jobs["catalog"].Steps
	var script, artifactDir string
	for _, step := range steps {
		if step.Name == "Prepare the published catalog" {
			script = step.Run
			if step.Continue || step.If != "" {
				t.Fatal("catalog preparation must run and stop upload on failure")
			}
		}
		if strings.HasPrefix(step.Uses, "actions/upload-pages-artifact@") {
			if script == "" || step.If != "" {
				t.Fatal("Pages upload must follow successful catalog preparation")
			}
			artifactDir = step.With["path"].(string)
		}
	}
	if artifactDir == "" {
		t.Fatal("missing Pages artifact path")
	}

	// Only the crawl and HTTP fetch are stubbed. Carry-forward uses the real decoder.
	bin := t.TempDir()
	validator := filepath.Join(bin, "validator")
	build := exec.Command("go", "build", "-o", validator, "./cmd/acr-catalog")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build catalog validator: %v\n%s", err, out)
	}
	writeWorkflowTestCommand(t, bin, "curl", `#!/usr/bin/env bash
set -euo pipefail
while [[ "$1" != --output ]]; do shift; done
printf '%s' "$PRIOR" > "$2"
printf '%s' "$HTTP_STATUS"
exit "$FETCH_EXIT"
`)
	const crawlStub = `#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == -check ]]; then exec "$VALIDATOR" "$@"; fi
case "$1" in
  -prior) [[ "$HTTP_STATUS" == 200 ]] || exit 90; "$VALIDATOR" -check "$2"; shift 2 ;;
  -bootstrap) [[ "$HTTP_STATUS" == 404 ]] || exit 90; shift ;;
  *) exit 2 ;;
esac
[[ "$1" == -out && "$#" == 2 ]]
printf '%s' "$NEXT" > "$2"
exit "$CRAWL_EXIT"
`
	fixture, err := os.ReadFile(filepath.Join(root, "website/tests/fixtures/catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	listed := string(fixture)
	invalid := strings.Replace(listed, `"repository_id":"1001",`, "", 1)
	const empty = "{\"schema_version\":1,\"generated_at\":\"2025-12-24T03:17:00Z\",\"partial\":false,\"plugins\":[]}\n"
	partial := strings.Replace(empty, "false", "true", 1)
	partialListed := strings.Replace(listed, `"partial":false`, `"partial":true`, 1)

	for _, tc := range []struct {
		name, event, token, httpStatus string
		prior, next, want              string
		fetchExit, crawlExit           string
		status                         int
	}{
		{"carry unchanged", "push", "", "200", listed, "", listed, "0", "0", 0},
		{"invalid carry", "push", "", "200", invalid, "", "", "0", "0", 1},
		{"manual before bootstrap", "workflow_dispatch", "", "404", "", "", "", "0", "0", 0},
		{"manual crawl", "workflow_dispatch", "fixture", "200", listed, partialListed, partialListed, "0", "0", 0},
		{"missing secret", "schedule", "", "200", listed, "", listed, "0", "0", 0},
		{"bootstrap", "schedule", "fixture", "404", "", listed, listed, "0", "0", 0},
		{"withdraw last listing", "schedule", "fixture", "200", listed, empty, empty, "0", "0", 0},
		{"partial with rows", "schedule", "fixture", "200", listed, partialListed, partialListed, "0", "0", 0},
		{"withdraw last listing after a partial pass", "schedule", "fixture", "200", listed, partial, partial, "0", "0", 0},
		{"failed crawl with output", "schedule", "fixture", "200", listed, empty, "", "0", "17", 17},
		{"HTTP error", "schedule", "fixture", "503", "", listed, "", "0", "0", 1},
		{"broken transfer", "schedule", "fixture", "200", listed, listed, "", "18", "0", 18},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, runner := t.TempDir(), t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, artifactDir), 0o755); err != nil {
				t.Fatal(err)
			}
			writeWorkflowTestCommand(t, runner, "acr-catalog", crawlStub)
			cmd := exec.Command("bash", "-e", "-c", script)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "RUNNER_TEMP=" + runner,
				"GITHUB_EVENT_NAME=" + tc.event, "GITHUB_RUN_ID=123", "GITHUB_RUN_ATTEMPT=1",
				"ACR_CATALOG_TOKEN=" + tc.token, "VALIDATOR=" + validator, "HTTP_STATUS=" + tc.httpStatus,
				"PRIOR=" + tc.prior, "NEXT=" + tc.next, "FETCH_EXIT=" + tc.fetchExit, "CRAWL_EXIT=" + tc.crawlExit,
			}
			output, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.status {
				t.Fatalf("expected exit %d, got %v\n%s", tc.status, err, output)
			}
			got, err := os.ReadFile(filepath.Join(dir, artifactDir, "catalog.json"))
			if tc.want == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected no staged catalog, got %q, %v", got, err)
				}
			} else if err != nil || string(got) != tc.want {
				t.Fatalf("staged catalog differs: %v\n%s", err, got)
			}
		})
	}
}
