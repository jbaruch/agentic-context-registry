package manifest

import (
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadAgentPlugins(t *testing.T) {
	const schema = `"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json"`
	for _, tc := range []struct {
		name        string
		document    string
		mcp         bool
		wantVersion string
		wantWarning string
		wantError   string
	}{
		{name: "valid", document: schema + `,"name":"a.-b","version":"1.2.3","author":{"url":"any string"},"keywords":["portable"]`, wantVersion: "1.2.3"},
		{name: "missing schema", document: `"name":"valid"`, wantError: "$schema must be"},
		{name: "non-string schema", document: `"$schema":1,"name":"valid"`, wantError: "$schema must be"},
		{name: "malformed JSON", document: schema + `,"name":`, wantError: "valid JSON object"},
		{name: "long name", document: schema + `,"name":"` + strings.Repeat("a", 65) + `"`, wantError: "name must be"},
		{name: "double hyphen", document: schema + `,"name":"has--double"`, wantError: "name must be"},
		{name: "schema", document: `"$schema":"https://example.org/plugin.schema.json","name":"valid"`, wantError: "$schema must be"},
		{name: "name", document: schema + `,"name":"two..dots"`, wantError: "name must be"},
		{name: "unknown", document: schema + `,"name":"valid","skills":1e1000`, wantVersion: "2.0.0", wantWarning: "unknown field"},
		{name: "extensions", document: schema + `,"name":"valid","extensions":false`, wantVersion: "2.0.0", wantWarning: "extensions must be an object"},
		{name: "foreign namespace", document: schema + `,"name":"valid","extensions":{"org.example":false}`, wantVersion: "2.0.0"},
		{name: "metadata type", document: schema + `,"name":"valid","keywords":[null]`, wantError: "keywords must be an array of strings"},
		{name: "author field", document: schema + `,"name":"valid","author":{"handle":"user"}`, wantError: "author allows only"},
		{name: "non-semantic version", document: schema + `,"name":"valid","version":"rolling"`, wantVersion: "2.0.0"},
		{name: "mcp", document: schema + `,"name":"valid"`, mcp: true, wantError: "mcp.json bundles MCP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fstest.MapFS{
				"plugin.json":                     {Data: []byte("{" + tc.document + "}")},
				"skills/guide/SKILL.md":           {Data: []byte("---\nname: guide\ndescription: A guide.\n---\nFollow the guide.\n")},
				"skills/guide/references/info.md": {},
				"skills/group/nested/SKILL.md":    {},
				"org.example/skills/ext/SKILL.md": {},
			}
			if tc.mcp {
				root["mcp.json"] = &fstest.MapFile{Data: []byte("not JSON")}
			}
			value, files, warnings, err := LoadAgentPlugins(root, "upstream/plugin", "2.0.0", false)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || tc.mcp && !errors.Is(err, ErrAgentPluginsMCP) {
					t.Fatalf("load error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if value.Name != "upstream/plugin" || value.Source.Repository != "https://github.com/upstream/plugin" || value.Version != tc.wantVersion {
				t.Fatalf("resolved identity = %+v, version wanted %s", value, tc.wantVersion)
			}
			if want := []SkillArtifact{{ID: "guide", Path: "skills/guide"}}; !reflect.DeepEqual(value.Artifacts.Skills, want) {
				t.Errorf("skills = %v, want %v", value.Artifacts.Skills, want)
			}
			if want := []string{"plugin.json", "skills/guide/SKILL.md", "skills/guide/references/info.md"}; !reflect.DeepEqual(files, want) {
				t.Errorf("content files = %v, want %v", files, want)
			}
			if tc.wantWarning == "" && len(warnings) != 0 || tc.wantWarning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.wantWarning)) {
				t.Errorf("warnings = %q, want %q", warnings, tc.wantWarning)
			}
		})
	}
}

func TestLoadAgentPluginsSkipsInvalidSkill(t *testing.T) {
	root := fstest.MapFS{
		"plugin.json":                {Data: []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"plugin"}`)},
		"skills/invalid/SKILL.md":    {Data: []byte("---\nname: mismatch\ndescription: A skill.\n---\n")},
		"skills/bad-compat/SKILL.md": {Data: []byte("---\nname: bad-compat\ndescription: A skill.\ncompatibility: ''\n---\n")},
		"skills/bad-meta/SKILL.md":   {Data: []byte("---\nname: bad-meta\ndescription: A skill.\nmetadata: {version: 1}\n---\n")},
		"skills/1-good/SKILL.md":     {Data: []byte("---\nname: 1-good\ndescription: A skill.\n---\n")},
	}
	value, files, warnings, err := LoadAgentPlugins(root, "upstream/plugin", "1.0.0", false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []SkillArtifact{{ID: "1-good", Path: "skills/1-good"}}; !reflect.DeepEqual(value.Artifacts.Skills, want) {
		t.Errorf("skills = %v, want %v", value.Artifacts.Skills, want)
	}
	if want := []string{"plugin.json", "skills/1-good/SKILL.md"}; !reflect.DeepEqual(files, want) {
		t.Errorf("content files = %v, want %v", files, want)
	}
	if len(warnings) != 3 || !strings.Contains(warnings[0], "skills/bad-compat/SKILL.md") ||
		!strings.Contains(warnings[1], "skills/bad-meta/SKILL.md") || !strings.Contains(warnings[2], "skills/invalid/SKILL.md") {
		t.Errorf("warnings = %q, want an invalid skill diagnostic", warnings)
	}
}

type countingSkillFS struct {
	fstest.MapFS
	referenceReads int
}

func (f *countingSkillFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == "skills/guide/references" {
		f.referenceReads++
	}
	return f.MapFS.ReadDir(name)
}

func TestLoadAgentPluginsInventoriesSupportTreeOnce(t *testing.T) {
	root := &countingSkillFS{MapFS: fstest.MapFS{
		"plugin.json":                      {Data: []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"plugin"}`)},
		"skills/guide/SKILL.md":            {Data: []byte("---\nname: guide\ndescription: A guide.\n---\n")},
		"skills/guide/references/guide.md": {},
	}}
	_, files, _, err := LoadAgentPlugins(root, "upstream/plugin", "1.0.0", false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"plugin.json", "skills/guide/SKILL.md", "skills/guide/references/guide.md"}; !reflect.DeepEqual(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	if root.referenceReads != 1 {
		t.Fatalf("support directory read %d times, want one", root.referenceReads)
	}
}
