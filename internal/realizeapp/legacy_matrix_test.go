package realizeapp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// From the 77513fea baseline, 39f61e6 changed the freshness wrapper and its
// managedHash and outputHash in the lock. Each digest covers every file's path,
// mode and content except the checkout-local receipt, which contains inode metadata.
func TestLegacyAgentOutputs(t *testing.T) {
	expected := map[string]string{
		"claude-code/shared=false":              "d8a6f2084cdfddf5b3369abaafeb4f942b0b35a54f6feede8c0d205e6a3c515a",
		"claude-code/shared=true":               "d7eb19e248db27b0af86c0e344e877dbb496c2b70f160691ef170e750e5bffe0",
		"codex/shared=false":                    "24116b07d3171323052e8481462bc397c78e60349557da076b243df2d45b4861",
		"codex/shared=true":                     "498139301cca18f23a59d958df360e6e572af5d9d8f779f0f3928794e68f4b04",
		"claude-code+codex/shared=false":        "b591f6af54ec25b4a86af189d9fa5fd9e31f9ef64d29a721258e11b3c518a894",
		"claude-code+codex/shared=true":         "431afeb637306d7c8f91c3c94629ee725a3172310ca95784461bfc3f75872240",
		"cursor/shared=false":                   "20cde557f996aaa4e7aca52e40eeffe2cf445f4642144ca0a697b16487210630",
		"cursor/shared=true":                    "55beae5b52bd4918f10395227562c326f5615f8ae0dec40713f3832fee3a1cf2",
		"claude-code+cursor/shared=false":       "109b7f9d05cf7c0a240cf9dfb3dced138aaf923ec219a43f40b5a97a258db96f",
		"claude-code+cursor/shared=true":        "3ed5ccae32e04e5029db515bb133250c50461902359611952c667ab2063b5542",
		"codex+cursor/shared=false":             "2d85be4b4d842fb8440aea368aa0defb5c09afc435435b9a057a982ab2ce0fb0",
		"codex+cursor/shared=true":              "6f05aa6a33b7bcfa3cbe8bf60bb16fdd08ba5aa82fc006e5580d5833be0aa10a",
		"claude-code+codex+cursor/shared=false": "44a9d8c892586117f1e5f5e3febd134b705b7e35a0a0c17aca276964e73db55c",
		"claude-code+codex+cursor/shared=true":  "1e962bc2e39e7dd263f9d2d0bb741ae8de5f64eb16d0388165c751a58c442813",
	}
	for mask := 1; mask < 8; mask++ {
		var agents []string
		for i, id := range []string{"claude-code", "codex", "cursor"} {
			if mask&(1<<i) != 0 {
				agents = append(agents, id)
			}
		}
		for _, shared := range []bool{false, true} {
			key := fmt.Sprintf("%s/shared=%t", strings.Join(agents, "+"), shared)
			t.Run(key, func(t *testing.T) {
				root, loader, service := sharedSkillFixture(t, agents, shared, firstSource)
				state, err := dependency.LoadState(root)
				if err != nil {
					t.Fatal(err)
				}
				state.Project.Freshness = "outdated"
				if err := dependency.WriteState(root, state); err != nil {
					t.Fatal(err)
				}
				p := loader.packages[firstSource]
				p.manifest.Artifacts.Rules = []manifest.RuleArtifact{{ID: "guide", Path: "guide.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}}
				p.manifest.Artifacts.Scripts = []manifest.ScriptArtifact{{ID: "script", Path: "sample.sh"}}
				writeFixture(t, filepath.Join(p.root, "guide.md"), []byte("sample guidance\n"), 0644)
				writeFixture(t, filepath.Join(p.root, "sample.sh"), []byte("#!/bin/sh\nexit 0\n"), 0755)
				loader.packages[firstSource] = p
				initRepository(t, root)
				if _, err := service.Run(context.Background(), root, nil, realize.ModeApply); err != nil {
					t.Fatal(err)
				}
				tree := hashProjectTree(t, root)
				delete(tree, appliedPath)
				content, err := json.Marshal(tree)
				if err != nil {
					t.Fatal(err)
				}
				got := fmt.Sprintf("%x", sha256.Sum256(content))
				if got != expected[key] {
					t.Errorf("native files or ownership changed for %s: got %s, want %s", key, got, expected[key])
				}
			})
		}
	}
}
