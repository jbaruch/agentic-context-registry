package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
)

// TestRenamedProducerPublishRoundtrip walks the complete supported sequence a
// producer follows when its ACR package is hosted under a repository whose
// name differs from the Tessl plugin it was converted from.
//
// The sequence matters because two identities are involved and only one of
// them can be derived: `source.repository` must equal `https://github.com/` +
// `name`, so migration cannot be told the publication repository directly —
// it exits `invalid_source`. Migration runs under the original identity, which
// is what lets it record `source.tesslIdentity`, and the producer then edits
// only `name` and `source.repository` in the manifest it has not published
// yet. This test executes that sequence end to end and runs every command the
// realized content instructs an agent to run, so the documented procedure in
// docs/migration-producer.md cannot drift from what the CLI accepts.
func TestRenamedProducerPublishRoundtrip(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	const tesslIdentity = "legacy-workspace/advocate-plugin"
	for _, test := range []struct {
		name, published string
		foreign         bool
	}{
		{name: "renamed publication", published: "example/renamed", foreign: true},
		{name: "same-name republication", published: tesslIdentity},
	} {
		t.Run(test.name, func(t *testing.T) {
			published := test.published
			remote := newJourneyGitHub(t)
			producer := newJourneyProject(t, remote)
			root := journeyTesslPlugin(t, tesslIdentity)

			own := ".tessl/plugins/" + tesslIdentity + "/skills/review/check.sh"
			foreign := ".tessl/plugins/other-workspace/other-plugin/skills/review/check.sh"
			skill := "---\nname: review\ndescription: Renamed producer fixture.\n---\n\n# Review\n\n" +
				"Run `" + own + " --skill`.\n"
			if test.foreign {
				skill += "\nRun `" + foreign + " --foreign`.\n"
			}
			rule := "---\nalwaysApply: true\n---\n\n# Required helper\n\nRun `skills/review/check.sh --rule`.\n"
			reverify2Put(t, root, "skills/review/SKILL.md", skill, 0o644)
			reverify2Put(t, root, "skills/review/check.sh", "#!/bin/sh\nprintf '%s\\n' \"own:$1\"\n", 0o755)
			reverify2Put(t, root, "rules/always.md", rule, 0o644)

			if test.foreign {

				// Step 1 — migrate under the original identity. Naming the publication
				// repository here is what fails; the reviewer reproduced that exit.
				producer.runOnPath(root, 1, "migrate", "tessl-plugin", "--repository", "https://github.com/"+published)
				producer.runOnPath(root, 0, "migrate", "tessl-plugin", "--repository", "https://github.com/"+tesslIdentity)

				converted, err := os.ReadFile(filepath.Join(root, "agent-plugin.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(converted), "tesslIdentity: "+tesslIdentity) {
					t.Fatalf("migration did not record the Tessl identity:\n%s", converted)
				}

				// Step 2 — author the publication identity in the unpublished manifest,
				// leaving the recorded Tessl identity alone.
				renamed := strings.Replace(string(converted), "name: "+tesslIdentity, "name: "+published, 1)
				renamed = strings.Replace(renamed, "repository: https://github.com/"+tesslIdentity, "repository: https://github.com/"+published, 1)
				if renamed == string(converted) {
					t.Fatalf("the rename edited nothing:\n%s", converted)
				}
				reverify2Put(t, root, "agent-plugin.yaml", renamed, 0o644)

				// Step 3 — commit, tag and publish through the production client.
				journeyGit(t, root, "init", "-q", "-b", "main")
				journeyGit(t, root, "add", "-A")
				journeyGit(t, root, "commit", "-qm", "Publish the renamed conversion")
				journeyGit(t, root, "tag", "v1.0.0")
				commit := journeyGit(t, root, "rev-parse", "HEAD")
				remote.PublishSource(published, "v1.0.0", commit, journeyGitSourceArchive(t, root, "v1.0.0", commit))
				producer.runOnPath(root, 0, "publish")
				if releases := len(remote.Repository(published).Releases); releases != 1 {
					t.Fatalf("publish created %d releases, want 1", releases)
				}

			} else {

				// The already-published version, from before the Tessl identity was recorded.
				producer.runOnPath(root, 0, "migrate", "tessl-plugin", "--repository", "https://github.com/"+tesslIdentity)
				manifest := filepath.Join(root, "agent-plugin.yaml")
				firstManifest, err := os.ReadFile(manifest)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(manifest, []byte(strings.Replace(string(firstManifest), "  tesslIdentity: "+tesslIdentity+"\n", "", 1)), 0o644); err != nil {
					t.Fatal(err)
				}
				journeyGit(t, root, "init", "-q", "-b", "main")
				journeyGit(t, root, "add", "-A")
				journeyGit(t, root, "commit", "-qm", "Publish the first conversion")
				journeyGit(t, root, "tag", "v1.0.0")
				firstCommit := journeyGit(t, root, "rev-parse", "HEAD")
				remote.PublishSource(tesslIdentity, "v1.0.0", firstCommit, journeyGitSourceArchive(t, root, "v1.0.0", firstCommit))
				producer.runOnPath(root, 0, "publish")

				// Regenerate the manifest under the same identity.
				if err := os.Remove(manifest); err != nil {
					t.Fatal(err)
				}
				producer.runOnPath(root, 0, "migrate", "tessl-plugin", "--repository", "https://github.com/"+tesslIdentity)
				converted, err := os.ReadFile(manifest)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(converted), "tesslIdentity: "+tesslIdentity) {
					t.Fatalf("republished conversion did not record the Tessl identity:\n%s", converted)
				}
				// Step 5 is what the same-name branch used to skip: conversion regenerated
				// the published version, so tagging it again would fail.
				if !strings.Contains(string(converted), "version: 1.0.0") {
					t.Fatalf("conversion did not regenerate the published version:\n%s", converted)
				}
				bumped := strings.Replace(string(converted), "version: 1.0.0", "version: 1.1.0", 1)
				if err := os.WriteFile(manifest, []byte(bumped), 0o644); err != nil {
					t.Fatal(err)
				}

				journeyGit(t, root, "add", "-A")
				journeyGit(t, root, "commit", "-qm", "Republish with the recorded identity")
				journeyGit(t, root, "tag", "v1.1.0")
				secondCommit := journeyGit(t, root, "rev-parse", "HEAD")
				remote.PublishSource(tesslIdentity, "v1.1.0", secondCommit, journeyGitSourceArchive(t, root, "v1.1.0", secondCommit))
				producer.runOnPath(root, 0, "publish")

				repository := remote.Repository(tesslIdentity)
				if len(repository.Releases) != 2 {
					t.Fatalf("republication left %d releases, want the old one and the new one", len(repository.Releases))
				}
				if repository.Tags["v1.0.0"] != firstCommit {
					t.Fatalf("the earlier tag moved: %q, want %q", repository.Tags["v1.0.0"], firstCommit)
				}

			}

			// Step 4 — a consumer installs the publication and every instructed
			// command resolves to the helper it names.
			consumer := newJourneyProject(t, remote)
			consumer.run(0, "init", "--agent", "claude-code", "--agent", "codex", "--agent", "cursor", "--freshness", "none", "--non-interactive")
			if test.foreign {
				reverify2Put(t, consumer.root, foreign, "#!/bin/sh\nprintf '%s\\n' \"foreign:$1\"\n", 0o755)
			}
			consumer.run(0, "install", "github:"+published, "--non-interactive")
			consumer.run(0, "realize")
			consumer.run(0, "check")

			for _, agent := range []string{".claude", ".codex", ".cursor"} {
				body := readProjectFile(t, consumer, nativeSkillDirectory(agent, published, "review")+"/SKILL.md")
				commands := referenceCommands(t, body)
				want := 1
				if test.foreign {
					want++
				}
				if len(commands) != want {
					t.Fatalf("%s instructs %v, want %d helper commands", agent, commands, want)
				}
				assertRenamedHelper(t, consumer.root, commands[0], "own:--skill\n")
				if test.foreign {
					if fields := strings.Fields(commands[1]); fields[0] != foreign {
						t.Fatalf("%s redirected the foreign reference to %q", agent, fields[0])
					}
					assertRenamedHelper(t, consumer.root, commands[1], "foreign:--foreign\n")
				}

			}
			if body := readProjectFile(t, consumer, "CLAUDE.md"); !strings.Contains(body, "\n@AGENTS.md\n") || len(referenceCommands(t, body)) != 0 {
				t.Fatalf("CLAUDE.md must import the rule command: %s", body)
			}
			commands := referenceCommands(t, readProjectFile(t, consumer, "AGENTS.md"))
			if len(commands) != 1 {
				t.Fatalf("AGENTS.md carries %d rule commands (%v), want one", len(commands), commands)
			}
			assertRenamedHelper(t, consumer.root, commands[0], "own:--rule\n")
		})
	}
}

func assertRenamedHelper(t *testing.T, root, command, want string) {
	t.Helper()
	fields := strings.Fields(command)
	if got := runProjectHelper(t, root, fields); got != want {
		t.Fatalf("run %q = %q, want %q", command, got, want)
	}
}

// runProjectHelper executes one instructed command from the project
// directory. exec resolves a relative program against this process's
// directory, not Dir, so the join is what "run it from the project" means.
func runProjectHelper(t *testing.T, root string, fields []string) string {
	t.Helper()
	command := exec.Command(filepath.Join(root, filepath.FromSlash(fields[0])), fields[1:]...)
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("execute %v: %v\n%s", fields, err, output)
	}
	return string(output)
}
