package eval

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestCriteriaContract(t *testing.T) {
	checklist := func(count int) string {
		rows := make([]string, count)
		for i := range rows {
			rows[i] = fmt.Sprintf(`{"name":"c%d","description":"D","max_score":1}`, i)
		}
		return `{"context":"","type":"weighted_checklist","checklist":[` + strings.Join(rows, ",") + `]}`
	}
	if _, err := decodeCriteria([]byte(strings.Replace(rubric, ":2", fmt.Sprintf(":%d", maxTotalScore), 1))); err != nil {
		t.Fatalf("total at cap: %v", err)
	}
	got, err := decodeCriteria([]byte(checklist(10)))
	if err != nil || len(got) != 10 || got[9].ID != "c9" || got[9].Weight != 1 {
		t.Fatalf("upper boundary: %v %v", got, err)
	}
	for name, body := range map[string]string{
		"none": checklist(0), "eleven": checklist(11),
		"duplicate name":      strings.Replace(checklist(2), "c1", "c0", 1),
		"duplicate key":       strings.Replace(rubric, `"name":`, `"name":"first","name":`, 1),
		"unknown":             strings.Replace(rubric, `"name":`, `"notes":"extra","name":`, 1),
		"case":                strings.Replace(rubric, "context", "Context", 1),
		"trailing":            rubric + " {}",
		"null context":        strings.Replace(rubric, `"route"`, "null", 1),
		"type":                strings.Replace(rubric, "weighted_checklist", "score", 1),
		"missing description": strings.Replace(rubric, `"description":"names a station",`, "", 1),
		"missing name":        strings.Replace(rubric, `"name":"transfer",`, "", 1),
		"zero":                strings.Replace(rubric, ":2", ":0", 1),
		"negative":            strings.Replace(rubric, ":2", ":-1", 1),
		"fraction":            strings.Replace(rubric, ":2", ":1.5", 1),
		"over cap":            strings.Replace(rubric, ":2", fmt.Sprintf(":%d", maxTotalScore+1), 1),
		"overflow":            strings.Replace(checklist(2), ":1}]", fmt.Sprintf(":%d}]", math.MaxInt), 1),
		"summed over cap":     strings.Replace(checklist(2), `"max_score":1`, fmt.Sprintf(`"max_score":%d`, maxTotalScore/2+1), 2),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeCriteria([]byte(body)); err == nil {
				t.Fatalf("accepted %s", body)
			}
		})
	}
}

func TestSuiteFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		file  string
		body  string
		valid bool
	}{
		{"blank", "task.md", " \n", false},
		{"exact size", "task.md", strings.Repeat("x", 256<<10), true},
		{"oversize", "task.md", strings.Repeat("x", 256<<10+1), false},
		{"invalid encoding", "task.md", "a\xff", false},
		{"third file", "extra.txt", "extra", false},
		{"link to task", "task.md", "link", false},
		{"link to scenario", "", "link", false},
		{"link to suite ancestor", "root", "link", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := checkout(t, "a")
			path := filepath.Join(dir, "evals", "a", tc.file)
			if tc.body == "link" {
				if tc.file == "root" {
					path = filepath.Join(dir, "evals")
				}
				// Target another valid entry inside the suite so only the link check refuses it.
				real := filepath.Join(dir, "evals", "b")
				write(t, dir, "evals/b/task.md", "Find a route.")
				write(t, dir, "evals/b/criteria.json", rubric)
				switch tc.file {
				case "root":
					real = filepath.Join(dir, "evals-real")
					if err := os.Rename(path, real); err != nil {
						t.Fatal(err)
					}
				case "task.md":
					real = filepath.Join(dir, "evals", "b", "task.md")
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				default:
					if err := os.RemoveAll(path); err != nil {
						t.Fatal(err)
					}
				}
				target, err := filepath.Rel(filepath.Dir(path), real)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, dir, "evals/a/"+tc.file, tc.body)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			pkg := manifest.Manifest{Evals: "evals", SchemaVersion: 5}
			_, err = discover(root, pkg, "")
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t, error=%v", tc.valid, err)
			}
		})
	}
}

func TestCustomSuiteRoot(t *testing.T) {
	dir := checkout(t, "skills/search/a")
	if err := os.Rename(filepath.Join(dir, "evals"), filepath.Join(dir, "checks")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "agent-plugin.yaml")
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "agent-plugin.yaml", strings.Replace(string(body), "schemaVersion: 2", "schemaVersion: 5\nevals: checks", 1))
	code, out, stderr := invoke(t, dir)
	if code != 0 || !strings.Contains(out, "skills/search/a") {
		t.Fatalf("%d %s %s", code, out, stderr)
	}
}
