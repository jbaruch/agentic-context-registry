package opencode

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestDescriptorAndCapabilities(t *testing.T) {
	t.Parallel()
	native := New()
	want := adapter.Descriptor{ID: "opencode", Version: "1.0.0", Boundary: adapter.CurrentBoundaryVersion}
	if got := native.Descriptor(); got != want {
		t.Fatalf("descriptor = %+v, want %+v", got, want)
	}
	if got, want := native.SupportedArtifacts(), []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule, adapter.ArtifactSkill}; !reflect.DeepEqual(got, want) {
		t.Fatalf("artifacts = %v, want %v", got, want)
	}
	// OpenCode never emits session-end.
	wantEvents := []manifest.HookEvent{manifest.HookPostToolUse, manifest.HookPreToolUse, manifest.HookSessionStart, manifest.HookStop, manifest.HookUserPromptSubmit}
	if got := native.SupportedEvents(); !reflect.DeepEqual(got, wantEvents) {
		t.Fatalf("events = %v, want %v", got, wantEvents)
	}
	if got := native.SkillsRoot(); got != SkillsRoot {
		t.Fatalf("skills root = %q, want %q", got, SkillsRoot)
	}
}

func TestDetectUsesOnlyOpencodeConfiguration(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		files    []string
		detected bool
	}{
		{name: "empty project"},
		{name: "instruction and skill trees are shared", files: []string{"AGENTS.md", "CLAUDE.md", ".claude/skills/a/SKILL.md", ".agents/skills/a/SKILL.md"}},
		{name: "opencode.json", files: []string{"opencode.json"}, detected: true},
		{name: "opencode.jsonc", files: []string{"opencode.jsonc"}, detected: true},
		{name: "directory config", files: []string{".opencode/opencode.json"}, detected: true},
		{name: "directory config with comments", files: []string{".opencode/opencode.jsonc"}, detected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, file := range test.files {
				path := filepath.Join(root, filepath.FromSlash(file))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := adapter.NewRootSnapshot(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := snapshot.Close(); err != nil {
					t.Error(err)
				}
			})
			detection, err := New().Detect(context.Background(), adapter.DetectRequest{Project: snapshot})
			if err != nil {
				t.Fatal(err)
			}
			if detection.Detected != test.detected {
				t.Fatalf("detected = %v (%v), want %v", detection.Detected, detection.Evidence, test.detected)
			}
		})
	}
}
