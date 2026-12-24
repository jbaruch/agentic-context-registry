package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/catalog"
)

var fixtureNow = time.Date(2025, 12, 24, 3, 17, 0, 0, time.UTC)

type fixedClock struct{}

func (fixedClock) Now() time.Time { return fixtureNow }

const fresh = `{"schema_version":1,"source":"github:owner/fresh","repository_id":"42","version":"1.0.0","tag":"v1.0.0","commit":"` +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `","checked_at":"2025-12-23T03:17:00Z","skills":[],"rules":[],"scripts":[],"hooks":[]}`

func writePrior(t *testing.T, directory, contents string) string {
	t.Helper()
	path := filepath.Join(directory, "prior.json")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunRepublishesThePriorCatalog(t *testing.T) {
	directory := t.TempDir()
	expired := strings.NewReplacer("owner/fresh", "owner/stale", "2025-12-23", "2025-12-17").Replace(fresh)
	prior := writePrior(t, directory, `{"schema_version":1,"generated_at":"2025-12-23T03:17:00Z","partial":false,"plugins":[`+fresh+","+expired+"]}\n")
	out := filepath.Join(directory, "catalog.json")
	var stdout, stderr bytes.Buffer

	if exit := run(context.Background(), []string{"-prior", prior, "-out", out}, fixedClock{}, &stdout, &stderr); exit != 0 {
		t.Fatalf("exit = %d, stderr = %s", exit, &stderr)
	}
	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	value, err := catalog.Decode(file)
	if err != nil || value.GeneratedAt != "2025-12-24T03:17:00Z" || len(value.Plugins) != 1 || value.Plugins[0].Source != "github:owner/fresh" {
		t.Fatalf("catalog = %#v, %v", value, err)
	}
	if want := "partial=true\nexpired=1\npublished=1\nskipped=2\n"; stdout.String() != want {
		t.Fatalf("report = %q, want %q", &stdout, want)
	}
}

func TestRunRefusesUnavailablePrior(t *testing.T) {
	directory := t.TempDir()
	out := filepath.Join(directory, "catalog.json")
	for name, path := range map[string]string{
		"missing":     filepath.Join(directory, "missing.json"),
		"corrupt":     writePrior(t, t.TempDir(), "{"),
		"unsupported": writePrior(t, t.TempDir(), `{"schema_version":2,"generated_at":"2025-12-24T03:17:00Z","partial":false,"plugins":[]}`+"\n"),
	} {
		var stdout, stderr bytes.Buffer
		if exit := run(context.Background(), []string{"-prior", path, "-out", out}, fixedClock{}, &stdout, &stderr); exit != 1 {
			t.Fatalf("%s: exit = %d", name, exit)
		}
		if !strings.Contains(stderr.String(), "Repair or restore it") || stdout.Len() != 0 {
			t.Fatalf("%s: stderr = %q, stdout = %q", name, &stderr, &stdout)
		}
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unavailable prior still wrote a catalog: %v", err)
	}
}

func TestRunReportsOutputFailures(t *testing.T) {
	directory := t.TempDir()
	prior := writePrior(t, directory, `{"schema_version":1,"generated_at":"2025-12-23T03:17:00Z","partial":false,"plugins":[]}`+"\n")
	var stdout, stderr bytes.Buffer
	if exit := run(context.Background(), []string{"-prior", prior, "-out", filepath.Join(directory, "absent", "catalog.json")}, fixedClock{}, &stdout, &stderr); exit != 1 ||
		!strings.Contains(stderr.String(), "write catalog") {
		t.Fatalf("unwritable -out: exit = %d, stderr = %q", exit, &stderr)
	}

	stderr.Reset()
	if exit := run(context.Background(), []string{"-prior", prior, "-out", filepath.Join(directory, "catalog.json")}, fixedClock{}, failingWriter{}, &stderr); exit != 1 ||
		!strings.Contains(stderr.String(), "write report") {
		t.Fatalf("broken stdout: exit = %d, stderr = %q", exit, &stderr)
	}
}

func TestRunRejectsIncompleteUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := run(context.Background(), []string{"-out", "catalog.json"}, fixedClock{}, &stdout, &stderr); exit != 2 {
		t.Fatalf("exit = %d", exit)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }
