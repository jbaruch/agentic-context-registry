package dependency

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"go.yaml.in/yaml/v4"
)

func TestSkillsSHSchemaFloors(t *testing.T) {
	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	const source = "skills-sh:acme/tools#show-me"
	commit := strings.Repeat("b", 40)
	digest := "sha256:" + strings.Repeat("c", 64)
	declaration := Declaration{Source: source, Requested: "latest"}
	row := LockedDependency{Source: source, Requested: "latest", Kind: ResolutionCommit, Commit: commit, ContentHash: digest}
	// npm sorts first. Its lower grade must not hide the later skills-sh owner.
	var targets []realize.Target
	for _, s := range []string{"npm:acme/tools", source} {
		targets = append(targets, realize.Target{Path: fmt.Sprintf(".codex/skills/%d/SKILL.md", len(targets)), Mode: 0644, Ownership: realize.OwnershipGenerated, OutputHash: digest, Entries: []realize.Entry{{Source: s, ArtifactID: "show-me", SourcePath: "skills/show-me/SKILL.md", Adapter: "codex", AdapterVersion: "1", ArtifactKind: realize.ArtifactFile, ManagedHash: digest}}})
	}
	ledger, err := realize.EncodeLedger(realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: targets})
	if err != nil || ledger["schemaVersion"] != 5 {
		t.Fatalf("encode mixed ownership: %v, %v", ledger, err)
	}
	for _, tc := range []struct {
		name                 string
		decl, row, ownership bool
		project, lock        int
	}{
		{"declaration", true, false, false, 11, 2}, {"resolution", true, true, false, 11, 9}, {"realized", true, true, true, 11, 9}, {"retained", false, false, true, 2, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := State{Project: Project{SchemaVersion: 2}, Lock: Lockfile{SchemaVersion: 2}}
			if tc.decl {
				state.Project.Dependencies = []Declaration{declaration}
			}
			if tc.row {
				state.Lock.Dependencies = []LockedDependency{row}
			}
			if tc.ownership {
				state.Lock.Realization = mapsClone(ledger)
			}
			projectData, lockData, err := MarshalState(state)
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			writeStateFixture(t, root, string(projectData), string(lockData))
			loaded, err := LoadState(root)
			if err != nil || loaded.Project.SchemaVersion != tc.project || loaded.Lock.SchemaVersion != tc.lock {
				t.Fatalf("loaded grades %d/%d, error %v", loaded.Project.SchemaVersion, loaded.Lock.SchemaVersion, err)
			}
			if err := validateDependencySchema(t, projectSchema, loaded.Project); err != nil {
				t.Fatal(err)
			}
			if err := validateDependencySchema(t, lockSchema, loaded.Lock); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{"project", "lock", "ledger"} {
				p, l := loaded.Project, loaded.Lock
				schema := lockSchema
				var value any
				switch file {
				case "project":
					if !tc.decl {
						continue
					}
					p.SchemaVersion--
					schema = projectSchema
					value = p
				case "lock":
					if tc.lock < 9 {
						continue
					}
					l.SchemaVersion--
					value = l
				case "ledger":
					if !tc.ownership {
						continue
					}
					l.Realization = mapsClone(l.Realization)
					l.Realization["schemaVersion"] = 4
					value = l
				}
				if err := validateDependencySchema(t, schema, value); err == nil {
					t.Errorf("schema accepted under-stamped %s", file)
				}
				pb, err := yaml.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				lb, err := yaml.Marshal(l)
				if err != nil {
					t.Fatal(err)
				}
				writeStateFixture(t, root, string(pb), string(lb))
				if _, err := LoadState(root); err == nil || !strings.Contains(err.Error(), "set schemaVersion") {
					t.Errorf("loading under-stamped %s: %v", file, err)
				}
			}
		})
	}
}

func TestSkillsSHWireFields(t *testing.T) {
	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	const source = "skills-sh:acme/tools#show-me"
	commit := strings.Repeat("1", 36) + "e400"
	digest := "sha256:" + strings.Repeat("b", 64)
	decl := map[string]any{"source": source, "requested": commit}
	row := map[string]any{"source": source, "requested": commit, "kind": "commit", "commit": commit, "contentHash": digest}
	check := func(t *testing.T, d, l map[string]any, validProject, validLock, validState bool) {
		t.Helper()
		project := map[string]any{"schemaVersion": 11, "dependencies": []any{d}}
		lock := map[string]any{"schemaVersion": 9, "dependencies": []any{l}}
		if (validateDependencySchema(t, projectSchema, project) == nil) != validProject || (validateDependencySchema(t, lockSchema, lock) == nil) != validLock {
			t.Fatalf("unexpected schema verdict for declaration %v, lock %v", d, l)
		}
		p, err := json.Marshal(project)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(lock)
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		writeStateFixture(t, root, string(p), string(b))
		state, err := LoadState(root)
		if (err == nil) != validState {
			t.Fatalf("LoadState = %v", err)
		}
		if validState {
			wire, err := json.Marshal(state.Lock.Dependencies[0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(wire), "packageVersion") {
				t.Fatalf("unexpected version in %s", wire)
			}
		}
	}
	check(t, decl, row, true, true, true)
	number := json.Number(commit)
	d := mapsClone(decl)
	d["requested"] = number
	check(t, d, row, false, true, false)
	for _, key := range []string{"requested", "commit"} {
		l := mapsClone(row)
		l[key] = number
		check(t, decl, l, true, false, false)
	}
	for _, key := range []string{"path", "hold", "tag", "releaseId", "packageVersion"} {
		for _, v := range []any{nil, "", 0} {
			t.Run(fmt.Sprintf("%s-%v", key, v), func(t *testing.T) {
				l := mapsClone(row)
				l[key] = v
				check(t, decl, l, true, false, false)
				if key == "path" || key == "hold" {
					d := mapsClone(decl)
					d[key] = v
					check(t, d, row, false, true, false)
				}
			})
		}
	}
	for _, pair := range [][2]string{{"commit", strings.Repeat("A", 40)}, {"commit", "abc1234"}, {"kind", "release"}, {"contentHash", strings.ToUpper(digest)}, {"requested", "v1"}} {
		l := mapsClone(row)
		l[pair[0]] = pair[1]
		check(t, decl, l, true, false, false)
	}
	l := mapsClone(row)
	l["commit"] = strings.Repeat("c", 40)
	check(t, decl, l, true, true, false)
	l = mapsClone(row)
	l["requested"] = "latest"
	check(t, decl, l, true, true, false)
}
