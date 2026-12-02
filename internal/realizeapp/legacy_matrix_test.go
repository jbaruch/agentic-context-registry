package realizeapp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// From the 77513fea baseline, 39f61e6 changed the freshness wrapper and its
// managedHash and outputHash in the lock. Each digest covers every file's path,
// mode and content except the checkout-local receipt, which contains inode metadata.
func TestLegacyAgentOutputs(t *testing.T) {
	expected := map[string]string{
		"claude-code/shared=false":              "038dd3736c8e06ac3539a9a2943546b46a71bcd581c9be762016b179a8b45e9b",
		"claude-code/shared=true":               "9da3730daaabaad203eec7abf97c7acc2fd7ad6fd3732a0785c8e4e1220b9bcd",
		"codex/shared=false":                    "4b9158ea8aa0167adf096ecfdabb32ec83dfb2e6a6d648f9ad81e5cd3d056527",
		"codex/shared=true":                     "d3973f4fa22be9b79cf687bad9c78033b5d7aae9402bffd6464a9a444e58852e",
		"claude-code+codex/shared=false":        "fe24e84424ded6b036204bf678b547b658fd59c7e810f4fea045f2877e155d44",
		"claude-code+codex/shared=true":         "3bb3c2c30b8bdf0fe8d778015427bba6f9d50b64d1a4cfb8c383401fe963d903",
		"cursor/shared=false":                   "cecfcdc01203f5d3cd697e3330620d272db5de5b5f28b48f34032d2c876a6e72",
		"cursor/shared=true":                    "da4e46bb79b34d3c84a20f7e31004736240f973f0f3fbca0a6108822cf769099",
		"claude-code+cursor/shared=false":       "abbb0ade59615668e53b7ab8dede8dc370732943454a38620be509c3d5a01a6a",
		"claude-code+cursor/shared=true":        "09ef2ada45392ec8e3d24c9d9e3c0b22b0e32c8590d093ce166899ad04871eac",
		"codex+cursor/shared=false":             "0a4e62d33adebeb0a0e9ad345b17f683dbda5a0d6f2c9573d1b8f0166650bc1c",
		"codex+cursor/shared=true":              "2e0539752496fcd0de50cab21c092f1da9e41899f95e9bbfc00a1f419e1266e0",
		"claude-code+codex+cursor/shared=false": "9586727fa77bd8c236de2ba65b1ddc376dca54708fbf042751acd23ce9cb2f18",
		"claude-code+codex+cursor/shared=true":  "11928ae8fe78fe96aa0fd8a1c605c8aee4ab4fbba66d9d5162d74a471e8ae7be",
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
