package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/tarball"
)

func TestLongSelectedPluginInstallRealizeRetry(t *testing.T) {
	const repository = "example/team-plugins"
	const rootSource = "github:" + repository
	alpha := strings.Repeat("p", 229) + "a"
	beta := strings.Repeat("p", 229) + "b"
	sources := []string{rootSource, rootSource + "#" + alpha, rootSource + "#" + beta}
	commit := journeyCommit(repository, "1.0.0")
	archiveRoot := journeyArchiveRoot(repository, commit)
	dirs := strings.NewReplacer("plugins/alpha/", "plugins/"+alpha+"/", "plugins/beta/", "plugins/"+beta+"/")
	var archive tarball.Writer // PAX encodes the long package paths.
	for _, file := range selectedPluginFiles(repository, "1.0.0") {
		mode := os.FileMode(0o644)
		if file.executable {
			mode = 0o755
		}
		if strings.HasSuffix(file.path, "/boundaries.md") || strings.HasSuffix(file.path, "/SKILL.md") {
			file.body += "Read `skills/advocate/SKILL.md`.\n"
		}
		if err := archive.Add(archiveRoot+"/"+dirs.Replace(file.path), mode, []byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	compressed, _, err := archive.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	github := newJourneyGitHub(t)
	github.SeedRelease(repository, "v1.0.0", commit, compressed)
	project := newJourneyProject(t, github)
	reverify2Put(t, project.root, "agents.yaml", "schemaVersion: 4\nagents: [codex, cursor]\nfreshness: none\nsharedSkills: true\n", 0o644)
	for _, source := range sources {
		project.run(0, "install", source, "--non-interactive")
	}
	project.run(0, "realize")
	settled := project.snapshot()
	project.run(0, "realize")
	project.assertUnchanged(settled, "repeat realization of long sibling selectors")
	assertNoInstructionJournal(t, project.root)

	name := func(source, id string) string {
		if source == rootSource {
			return "acr__example__team-plugins__" + id
		}
		return fmt.Sprintf("acr____%x", sha256.Sum256([]byte(source+"\x00"+id)))
	}
	state := loadJourneyState(t, project)
	if len(state.Project.Dependencies) != len(sources) || len(state.Lock.Dependencies) != len(sources) {
		t.Fatal("expected a declaration and a lock for each installed source")
	}
	wantOwners := make(map[string]string)
	for i, label := range []string{"root", "alpha", "beta"} {
		source := sources[i]
		if state.Project.Dependencies[i].Source != source || state.Lock.Dependencies[i].Source != source {
			t.Fatalf("missing full declaration or lock for %s", source)
		}
		hook := ".codex/hooks/" + name(source, "session-start") + "/session-start.sh"
		wantOwners[hook] = source
		assertProjectFile(t, project, hook, "#!/bin/sh\nprintf '%s\\n' '"+label+" 1.0.0'\n", 0o755)
		if !strings.Contains(readProjectFile(t, project, ".codex/config.toml"), hook) {
			t.Fatalf("missing hook registration for %s", hook)
		}
		skill := name(source, "advocate") + "/SKILL.md"
		// Cursor loads the AGENTS.md rules and the shared skills.
		for file, reference := range map[string]string{
			"AGENTS.md":               ".agents/skills/" + skill,
			".agents/skills/" + skill: ".agents/skills/" + skill,
		} {
			if !strings.Contains(readProjectFile(t, project, file), "`"+reference+"`") {
				t.Fatalf("%s missing rebased reference to %s", file, reference)
			}
		}
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct{ Ledger realize.Ledger }
	if err := json.Unmarshal([]byte(readProjectFile(t, project, ".agents/.acr-applied.json")), &receipt); err != nil {
		t.Fatal(err)
	}
	for _, inventory := range []realize.Ledger{ledger, receipt.Ledger} {
		owners := make(map[string]string)
		for _, target := range inventory.Targets {
			for _, entry := range target.Entries {
				if strings.HasPrefix(target.Path, ".codex/hooks/") && entry.ArtifactID == "session-start" {
					owners[target.Path] = entry.Source
				}
			}
		}
		if !reflect.DeepEqual(owners, wantOwners) {
			t.Fatalf("hook ownership = %v, want %v", owners, wantOwners)
		}
	}
	project.run(0, "realize", "--track")
	project.run(0, "verify")
	project.run(0, "uninstall", sources[1])
	remaining := project.snapshot()
	for hook, source := range wantOwners {
		registered := strings.Contains(readProjectFile(t, project, ".codex/config.toml"), hook)
		if registered != (source != sources[1]) {
			t.Fatalf("registration for %s after uninstall: %t", source, registered)
		}
		if source == sources[1] {
			assertProjectAbsent(t, project, hook)
		} else if remaining[hook] != settled[hook] {
			t.Fatalf("uninstall changed the surviving hook %s", hook)
		}
	}
	project.run(0, "realize")
	project.run(0, "verify")
}

func TestSelectedGitHubPluginLifecycle(t *testing.T) {
	const repository = "example/team-plugins"
	const source = "github:" + repository
	const alpha = source + "#alpha"
	const beta = source + "#beta"
	const alphaStem = "acr___example__team-plugins__alpha__"
	const betaStem = "acr___example__team-plugins__beta__"
	const rootStem = "acr__example__team-plugins__"

	github := newJourneyGitHub(t)
	project := newJourneyProject(t, github)
	reverify2Put(t, project.root, "agents.yaml", "schemaVersion: 4\nagents: [codex]\nfreshness: none\nsharedSkills: true\n", 0o644)
	reverify2Put(t, project.root, "AGENTS.md", "# Local guidance\n", 0o644)
	seed := func(version string) *journeyRelease {
		commit := journeyCommit(repository, version)
		archive := journeyGitHubArchive(t, journeyArchiveRoot(repository, commit), commit, selectedPluginFiles(repository, version))
		return github.SeedRelease(repository, "v"+version, commit, archive)
	}
	first := seed("1.0.0")
	project.run(0, "install", repository, "--non-interactive")
	project.run(0, "install", alpha, "--non-interactive")
	project.run(0, "install", repository+"#beta@v1.0.0", "--non-interactive")
	state := loadJourneyState(t, project)
	sources := []string{source, alpha, beta}
	requested := []string{"latest", "latest", "v1.0.0"}
	hashes := make(map[string]bool)
	if len(state.Project.Dependencies) != len(sources) || len(state.Lock.Dependencies) != len(sources) {
		t.Fatalf("want three declarations and locks, got %#v / %#v", state.Project.Dependencies, state.Lock.Dependencies)
	}
	for i, name := range sources {
		declared, locked := state.Project.Dependencies[i], state.Lock.Dependencies[i]
		if declared.Source != name || declared.Requested != requested[i] || locked.Source != name || locked.Requested != requested[i] ||
			locked.ReleaseID != first.ID || locked.Commit != first.Target || locked.Tag != first.Tag || hashes[locked.ContentHash] {
			t.Fatalf("unexpected declaration/lock for %s: %#v / %#v", name, declared, locked)
		}
		hashes[locked.ContentHash] = true
	}
	github.ResetRequests()
	installed := project.snapshot()
	project.run(0, "install", alpha+"@v9.0.0", "--if-missing", "--non-interactive", "--lock-only")
	project.assertUnchanged(installed, "selected --if-missing")
	if len(github.Requests()) != 0 {
		t.Fatalf("selected --if-missing queried GitHub: %v", github.Requests())
	}

	project.run(0, "realize")
	// The receipt envelope has its own version, independent of ownership syntax.
	const receiptPath = ".agents/.acr-applied.json"
	receiptData := readProjectFile(t, project, receiptPath)
	ledger, err := realize.DecodeAppliedReceipt([]byte(receiptData))
	if err != nil || ledger.SchemaVersion != 3 {
		t.Fatalf("selected receipt ledger schema = %d, error %v", ledger.SchemaVersion, err)
	}
	var receipt realize.AppliedReceipt
	if err := json.Unmarshal([]byte(receiptData), &receipt); err != nil || len(receipt.Files) == 0 {
		t.Fatalf("selected receipt lacks file evidence: %v", err)
	}
	broken := strings.Replace(receiptData, `"schemaVersion": 3`, `"schemaVersion": 2`, 1)
	if _, err := realize.DecodeAppliedReceipt([]byte(broken)); err == nil {
		t.Fatal("test mutation did not invalidate the selected receipt")
	}
	reverify2Put(t, project.root, receiptPath, broken, 0o644)
	project.run(0, "realize")
	repairedData := []byte(readProjectFile(t, project, receiptPath))
	repairedLedger, err := realize.DecodeAppliedReceipt(repairedData)
	if err != nil || !reflect.DeepEqual(repairedLedger, ledger) {
		t.Fatalf("repair did not recover the selected receipt ledger: %v", err)
	}
	var repaired realize.AppliedReceipt
	if err := json.Unmarshal(repairedData, &repaired); err != nil {
		t.Fatal(err)
	}
	if repaired.Checkout != receipt.Checkout || !reflect.DeepEqual(repaired.Files, receipt.Files) {
		t.Fatal("repair did not recover the checkout and file evidence")
	}
	if repaired.SchemaVersion != 2 || len(repaired.Directories) != 0 {
		t.Fatal("repair inferred lost directory creation evidence")
	}

	checkArtifacts := func(name, stem, payload string) {
		t.Helper()
		assertProjectFile(t, project, ".agents/skills/"+stem+"advocate/SKILL.md",
			"---\nname: advocate\ndescription: A synthetic skill.\n---\n"+payload, 0o644)
		assertProjectFile(t, project, ".codex/hooks/"+stem+"session-start/session-start.sh",
			"#!/bin/sh\nprintf '%s\\n' '"+strings.TrimSpace(payload)+"'\n", 0o755)
		if body := readProjectFile(t, project, "AGENTS.md"); !strings.Contains(body, "source="+name+" artifact=package-rules-") || !strings.Contains(body, payload) {
			t.Fatalf("AGENTS.md lost the rule or full owner %s: %s", name, body)
		}
		if body := readProjectFile(t, project, ".codex/config.toml"); !strings.Contains(body, stem+"session-start") {
			t.Fatalf("hook registration missing for %s: %s", name, body)
		}
	}
	checkArtifacts(source, rootStem, "root 1.0.0\n")
	checkArtifacts(alpha, alphaStem, "alpha 1.0.0\n")
	checkArtifacts(beta, betaStem, "beta 1.0.0\n")

	owners := func() map[string]map[string]realize.Entry {
		t.Helper()
		ledger, err := realize.DecodeLedger(loadJourneyState(t, project).Lock.Realization)
		if err != nil {
			t.Fatal(err)
		}
		result := make(map[string]map[string]realize.Entry)
		for _, target := range ledger.Targets {
			for _, entry := range target.Entries {
				if result[entry.Source] == nil {
					result[entry.Source] = make(map[string]realize.Entry)
				}
				result[entry.Source][target.Path+" "+entry.ArtifactID] = entry
			}
		}
		return result
	}
	originalOwners := owners()
	for i, stem := range []string{rootStem, alphaStem, betaStem} {
		entries := originalOwners[sources[i]]
		hasRuleBundle := false
		for key, entry := range entries {
			if strings.HasPrefix(key, "AGENTS.md package-rules-") && entry.ArtifactKind == realize.ArtifactManagedBlock {
				hasRuleBundle = true
			}
		}
		if entries[".agents/skills/"+stem+"advocate/SKILL.md advocate"].Adapter != "coordinator" ||
			!hasRuleBundle ||
			entries[".codex/config.toml session-start"].ArtifactKind != realize.ArtifactStructuredEntry {
			t.Fatalf("incomplete ownership for %s: %#v", sources[i], entries)
		}
	}

	settled := project.snapshot()
	second := seed("2.0.0")
	github.ResetRequests()
	project.run(0, "realize")
	project.assertUnchanged(settled, "locked realization after a new release")
	// Each selected source must authorize its warm hit against the locked commit.
	probe := "GET https://api.github.com/repos/" + repository + "/tarball/" + first.Target
	if requests := github.Requests(); !reflect.DeepEqual(requests, []string{probe, probe, probe}) {
		t.Fatalf("warm realize requests = %v, want only three authorization probes for the locked commit", requests)
	}

	project.run(0, "update", repository+"#alpha")
	updated := loadJourneyState(t, project).Lock.Dependencies
	if !reflect.DeepEqual(updated[0], state.Lock.Dependencies[0]) ||
		updated[1].Commit != second.Target || !reflect.DeepEqual(updated[2], state.Lock.Dependencies[2]) {
		t.Fatalf("selected update changed the wrong locks: %#v", updated)
	}
	project.run(0, "realize")
	checkArtifacts(alpha, alphaStem, "alpha 2.0.0\n")

	project.run(0, "install", alpha+"@v1.0.0", "--hold", "--non-interactive")
	held := loadJourneyState(t, project).Lock.Dependencies[1]
	if held.Commit != first.Target || held.Hold == nil || held.Hold.RejectedCommit != second.Target || held.Hold.RejectedReleaseID != second.ID {
		t.Fatalf("selected rollback lost the repository-wide hold barrier: %#v", held)
	}
	project.run(0, "update", alpha)
	if lock := loadJourneyState(t, project).Lock.Dependencies[1]; !reflect.DeepEqual(lock, held) {
		t.Fatalf("selected update bypassed the hold: %#v", lock)
	}
	project.run(0, "resume", repository+"#alpha")
	if lock := loadJourneyState(t, project).Lock.Dependencies[1]; !reflect.DeepEqual(lock, updated[1]) {
		t.Fatalf("selected resume did not restore the latest lock: %#v", lock)
	}

	project.run(0, "uninstall", repository+"#alpha")
	assertProjectAbsent(t, project, ".agents/skills/"+alphaStem+"advocate/SKILL.md")
	assertProjectAbsent(t, project, ".codex/hooks/"+alphaStem+"session-start/session-start.sh")
	if body := readProjectFile(t, project, "AGENTS.md"); strings.Contains(body, alpha) || !strings.HasPrefix(body, "# Local guidance\n") {
		t.Fatalf("uninstall did not preserve local content and remove only alpha: %s", body)
	}
	if body := readProjectFile(t, project, ".codex/config.toml"); strings.Contains(body, alphaStem) {
		t.Fatalf("uninstall retained the selected hook: %s", body)
	}
	checkArtifacts(source, rootStem, "root 1.0.0\n")
	checkArtifacts(beta, betaStem, "beta 1.0.0\n")
	remaining := owners()
	if remaining[alpha] != nil || !reflect.DeepEqual(remaining[source], originalOwners[source]) || !reflect.DeepEqual(remaining[beta], originalOwners[beta]) {
		t.Fatalf("uninstall changed the wrong ownership: %#v", remaining)
	}
	final := loadJourneyState(t, project)
	if !reflect.DeepEqual(final.Project.Dependencies, []dependency.Declaration{state.Project.Dependencies[0], state.Project.Dependencies[2]}) ||
		!reflect.DeepEqual(final.Lock.Dependencies, []dependency.LockedDependency{state.Lock.Dependencies[0], state.Lock.Dependencies[2]}) {
		t.Fatalf("uninstall changed the wrong declaration or lock: %#v", final)
	}

	project.run(0, "realize", "--track")
	project.run(0, "verify")
	tracked := loadJourneyState(t, project)
	if tracked.Project.SchemaVersion != 9 || tracked.Lock.SchemaVersion != 7 || tracked.Lock.RealizationHash == "" || tracked.Lock.Realization["schemaVersion"] != 3 {
		t.Fatal("tracked selected ownership requires project 9, lock 7 with digest, and ledger 3")
	}
	installedFiles := os.DirFS(project.root)
	for _, test := range []struct {
		name, path, from, to, diagnostic string
	}{
		{"project", dependency.ProjectFilename, "schemaVersion: 9\n", "schemaVersion: 8\n", "under schemaVersion 8\nset schemaVersion 9"},
		{"lock", dependency.LockFilename, "schemaVersion: 7\n", "schemaVersion: 6\n", "under schemaVersion 6\nset schemaVersion 7"},
		{"ledger", dependency.LockFilename, "    schemaVersion: 3\n", "    schemaVersion: 2\n", "set schemaVersion 3 in the realization ledger"},
	} {
		for _, marker := range []string{"", ".lock", ".staging-fixture/marker"} {
			t.Run(test.name+"/"+marker, func(t *testing.T) {
				project := newJourneyProject(t, nil)
				if err := os.CopyFS(project.root, installedFiles); err != nil {
					t.Fatal(err)
				}
				valid := readProjectFile(t, project, test.path)
				reverify2Put(t, project.root, test.path, strings.Replace(valid, test.from, test.to, 1), 0o644)
				const transactions = ".agents/.acr-transactions"
				if err := os.Mkdir(project.path(transactions), 0o750); err != nil {
					t.Fatal(err)
				}
				if marker != "" {
					reverify2Put(t, project.root, transactions+"/"+marker, "preserve these bytes\n", 0o640)
				}
				before := project.snapshot()
				refused := project.run(cli.ExitOperational, "realize")
				if !strings.Contains(refused.stderr, test.diagnostic) {
					t.Fatalf("schema refusal = %q, want %q", refused.stderr, test.diagnostic)
				}
				project.assertUnchanged(before, "schema refusal without a journal")
			})
		}
	}

	// Model a dependency edit awaiting cleanup. Codex and Cursor read the
	// shared skills only a full run refreshes, so their subsets are refused.
	// Claude imports the rule host Codex owns while Cursor reads both files.
	pruned, _, err := dependency.PruneDependency(tracked, beta)
	if err != nil {
		t.Fatal(err)
	}
	pruned.Project.Agents = []string{"claude-code", "codex", "cursor"}
	if err := dependency.WriteState(project.root, pruned); err != nil {
		t.Fatal(err)
	}
	before := project.snapshot()
	for _, agent := range []string{"codex", "cursor"} {
		if refused := project.run(cli.ExitUsage, "realize", "--agent", agent); !strings.Contains(refused.stderr, "--agent "+agent+" also needs") {
			t.Fatalf("%s subset refusal = %q", agent, refused.stderr)
		}
		project.assertUnchanged(before, "refused "+agent+" subset")
	}
	adaptertest.DisableCursorImports(t)
	if refused := project.run(cli.ExitUsage, "realize", "--agent", "claude-code"); !strings.Contains(refused.stderr, "--agent codex") {
		t.Fatalf("missing owner of imported rules: %s", refused.stderr)
	}
	project.assertUnchanged(before, "refused Claude subset")

	// With independent Claude and Codex hosts the subset can run. Start with
	// only Codex owning beta to prove that ownership survives the Claude run.
	tracked.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(project.root, tracked); err != nil {
		t.Fatal(err)
	}
	project.run(0, "realize")
	remaining = owners()
	if len(remaining[beta]) == 0 {
		t.Fatal("expected retained plugin ownership before the subset")
	}
	pruned, _, err = dependency.PruneDependency(loadJourneyState(t, project), beta)
	if err != nil {
		t.Fatal(err)
	}
	pruned.Project.Agents = []string{"claude-code", "codex"}
	if err := dependency.WriteState(project.root, pruned); err != nil {
		t.Fatal(err)
	}
	project.run(0, "realize", "--agent", "claude-code")
	carried := loadJourneyState(t, project)
	if carried.Project.SchemaVersion != 8 || carried.Lock.SchemaVersion != 7 || carried.Lock.Realization["schemaVersion"] != 3 ||
		!reflect.DeepEqual(owners()[beta], remaining[beta]) {
		t.Fatal("subset realization lost the omitted plugin ownership or understated its version")
	}
	project.run(0, "realize")
	project.run(0, "verify")
	ordinary := loadJourneyState(t, project)
	if ordinary.Project.SchemaVersion != 8 || ordinary.Lock.SchemaVersion != 6 || ordinary.Lock.Realization["schemaVersion"] != 2 {
		t.Fatal("removing the last selector must restore tracked project 8, lock 6, and coordinator ledger 2")
	}

}

func TestSelectedGitHubPluginRealizeValidatesRecoveredState(t *testing.T) {
	const interrupted = "schemaVersion: 8\nagents: [codex]\ndependencies:\n  - source: github:example/team-plugins#alpha\n    requested: latest\n"
	const journalDir = ".agents/.acr-transactions/interrupted"
	const repo = "example/team-plugins"
	github := newJourneyGitHub(t)
	commit := journeyCommit(repo, "1.0.0")
	github.SeedRelease(repo, "v1.0.0", commit, journeyGitHubArchive(t, journeyArchiveRoot(repo, commit), commit, selectedPluginFiles(repo, "1.0.0")))
	for _, test := range []struct {
		name, restored string
	}{
		{"valid", "schemaVersion: 8\nagents: [cursor]\nfreshness: none\ntrack_realized: true\n"},
		{"understated", strings.Replace(interrupted, "schemaVersion: 8", "schemaVersion: 7", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := newJourneyProject(t, github)
			journal := fmt.Sprintf(`{"schemaVersion":1,"id":"interrupted","entries":[{
				"path":"agents.yaml","beforeExists":true,"beforeImage":"before/000000",
				"beforeHash":"sha256:%x","beforeSize":%d,"beforeMode":%d,
				"afterExists":true,"afterHash":"sha256:%x","afterMode":%d}]}`,
				sha256.Sum256([]byte(test.restored)), len(test.restored), 0o640, sha256.Sum256([]byte(interrupted)), 0o644)
			reverify2Put(t, project.root, dependency.ProjectFilename, interrupted, 0o644)
			reverify2Put(t, project.root, journalDir+"/before/000000", test.restored, 0o600)
			reverify2Put(t, project.root, journalDir+"/manifest.json", journal, 0o600)
			if _, err := dependency.LoadState(project.root); err == nil || !strings.Contains(err.Error(), "under schemaVersion 8; set schemaVersion 9") {
				t.Fatalf("interrupted state did not fail admission as expected: %v", err)
			}
			recovered := project.run(cli.ExitOperational, "realize", "--json")
			assertProjectAbsent(t, project, journalDir)
			assertProjectAbsent(t, project, dependency.LockFilename)
			assertProjectFile(t, project, dependency.ProjectFilename, test.restored, 0o640)
			result, _ := journeyEnvelope(t, recovered.stderr)["result"].(map[string]any)
			if result["rolledBack"] != true || result["plan"] != nil {
				t.Fatal(recovered.stderr)
			}
			if !strings.Contains(recovered.stderr, cli.ProjectCommand(project.root, "acr", "install")) {
				t.Fatal(recovered.stderr)
			}
			project.run(0, "install")
			if test.name == "valid" {
				project.run(0, "verify")
			} else {
				state := loadJourneyState(t, project)
				if state.Project.SchemaVersion < 9 || len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Source != "github:"+repo+"#alpha" {
					t.Fatalf("install failed to repair restored declaration: %+v", state.Project)
				}
			}
		})
	}
}

func TestSelectedGitHubPluginFirstInstall(t *testing.T) {
	const repository = "example/team-plugins"
	const source = "github:" + repository
	github := newJourneyGitHub(t)
	project := newJourneyProject(t, github)
	commit := journeyCommit(repository, "1.0.0")
	archive := journeyGitHubArchive(t, journeyArchiveRoot(repository, commit), commit, selectedPluginFiles(repository, "1.0.0"))
	github.SeedRelease(repository, "v1.0.0", commit, archive)

	t.Run("dry run and default setup", func(t *testing.T) {
		project := newJourneyProject(t, github)
		before := project.snapshot()
		args := []string{"install", source + "#alpha", "--agent", "cursor", "--agent", "codex", "--non-interactive", "--json"}
		project.run(0, append(args, "--dry-run")...)
		project.assertUnchanged(before, "dry-run first selected install")
		project.run(0, args...)
		state := loadJourneyState(t, project)
		if !slices.Equal(state.Project.Agents, []string{"codex", "cursor"}) || state.Project.Freshness != "install" ||
			len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Source != source+"#alpha" {
			t.Fatalf("first selected install did not persist default setup with the lock: %#v", state)
		}
	})

	t.Run("unqualified repository with if-missing", func(t *testing.T) {
		project := newJourneyProject(t, github)
		alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
		github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
		project.run(0, "install", alpha.fullName, "--if-missing", "--agent", "codex", "--freshness", "none", "--non-interactive")
		state := loadJourneyState(t, project)
		if !slices.Equal(state.Project.Agents, []string{"codex"}) || state.Project.Freshness != "none" ||
			len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != alpha.source ||
			len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Commit != alpha.commit {
			t.Fatalf("first bare install produced unexpected state: %#v", state)
		}
	})

	const transactionDir = ".agents/.acr-transactions"
	const claimPath = transactionDir + "/.lock"
	const missingDiagnostic = `downloaded archive is missing the selected plugin manifest "plugins/missing/agent-plugin.yaml"`
	checkMissing := func(t *testing.T, project *journeyProject) string {
		t.Helper()
		before := project.snapshot()
		missing := runSelectedInstallWithObserver(t, project, source+"#missing", cli.ExitOperational, func(*http.Request) {
			project.assertUnchanged(before, "project during package resolution")
		})
		message, _ := journeyError(t, missing.stderr)["message"].(string)
		if !strings.Contains(message, missingDiagnostic) {
			t.Fatalf("missing plugin diagnostic = %q", missing.stderr)
		}
		project.assertUnchanged(before, "missing plugin on first install")
		return message
	}
	missingMessage := checkMissing(t, project)
	for _, existing := range []string{".agents", transactionDir, claimPath} {
		t.Run(existing, func(t *testing.T) {
			project := newJourneyProject(t, github)
			if existing == claimPath {
				reverify2Put(t, project.root, claimPath, "", 0o640)
			} else if err := os.MkdirAll(project.path(existing), 0o750); err != nil {
				t.Fatal(err)
			}
			checkMissing(t, project)
		})
	}

	// A first install must not leave a pending lock rollback unable to restore its before-image.
	const lock = "schemaVersion: 2\n# Interrupted lock write\n"
	journal := fmt.Sprintf(`{"schemaVersion":1,"id":"interrupted","entries":[{"path":%q,"afterExists":true,"afterHash":"sha256:%x","afterMode":416}]}`,
		dependency.LockFilename, sha256.Sum256([]byte(lock)))
	reverify2Put(t, project.root, dependency.LockFilename, lock, 0o640)
	reverify2Put(t, project.root, ".agents/.acr-transactions/interrupted/manifest.json", journal, 0o640)
	pending := project.snapshot()
	install := []string{"install", source + "#alpha", "--agent", "codex", "--freshness", "none", "--non-interactive", "--json", "--lock-only"}
	github.ResetRequests()
	refused := project.run(cli.ExitOperational, install...)
	if journeyError(t, refused.stderr)["code"] != cli.CodeRecoveryConflict || !strings.Contains(refused.stderr, dependency.LockFilename) {
		t.Fatalf("selected first install did not report pending lock recovery: %s", refused.stderr)
	}
	project.assertUnchanged(pending, "selected first install during lock recovery")
	if got := github.Requests(); len(got) != 0 {
		t.Fatalf("selected first install queried GitHub before refusing pending recovery: %v", got)
	}

	// A journal may also appear after the first read-only check, while GitHub is
	// serving the package. The late write guard must still refuse that install.
	late := newJourneyProject(t, github)
	var interrupted map[string]string
	refused = runSelectedInstallWithObserver(t, late, source+"#alpha", cli.ExitOperational, func(request *http.Request) {
		if request.URL.Host == journeyCodeloadHost {
			reverify2Put(t, late.root, dependency.LockFilename, lock, 0o640)
			reverify2Put(t, late.root, transactionDir+"/interrupted/manifest.json", journal, 0o640)
			interrupted = late.snapshot()
		}
	})
	if interrupted == nil || journeyError(t, refused.stderr)["code"] != cli.CodeRecoveryConflict || !strings.Contains(refused.stderr, dependency.LockFilename) {
		t.Fatalf("selected first install did not report recovery after resolution: %s", refused.stderr)
	}
	late.assertUnchanged(interrupted, "selected first install when a journal appeared during resolution")

	const native = "unrelated native output\n"
	const journalPath = transactionDir + "/native-pending/manifest.json"
	disjoint := fmt.Sprintf(`{"schemaVersion":1,"id":"native-pending","entries":[{"path":"native.txt","afterExists":true,"afterHash":"sha256:%x","afterMode":416}]}`,
		sha256.Sum256([]byte(native)))
	putDisjoint := func(t *testing.T, project *journeyProject) {
		t.Helper()
		reverify2Put(t, project.root, "native.txt", native, 0o640)
		reverify2Put(t, project.root, journalPath, disjoint, 0o640)
		reverify2Put(t, project.root, claimPath, "borrowed claim\n", 0o640)
		reverify2Put(t, project.root, transactionDir+"/.staging-borrowed/marker", "borrowed staging\n", 0o640)
	}
	checkDisjointRefusal := func(t *testing.T, project *journeyProject, message string) {
		t.Helper()
		for _, part := range []string{transactionDir + "/native-pending", project.root, "wrote no project state", "'acr realize --project '" + project.root + "'' without --track", "retry the same install"} {
			if !strings.Contains(message, part) {
				t.Fatalf("disjoint refusal missing %q: %s", part, message)
			}
		}
	}
	for _, duringFetch := range []bool{false, true} {
		t.Run(fmt.Sprintf("disjoint journal during fetch=%t", duringFetch), func(t *testing.T) {
			project := newJourneyProject(t, github)
			var snapshot map[string]string
			var refused journeyRun
			if duringFetch {
				refused = runSelectedInstallWithObserver(t, project, source+"#alpha", cli.ExitOperational, func(request *http.Request) {
					if request.URL.Host == journeyCodeloadHost {
						putDisjoint(t, project)
						snapshot = project.snapshot()
					}
				})
			} else {
				putDisjoint(t, project)
				checkMissing(t, project)
				snapshot = project.snapshot()
				text := project.run(cli.ExitOperational, install[:len(install)-1]...)
				checkDisjointRefusal(t, project, text.stderr)
				refused = project.run(cli.ExitOperational, install...)
			}
			diagnostic := journeyError(t, refused.stderr)
			if snapshot == nil || diagnostic["code"] != cli.CodePendingTransaction {
				t.Fatalf("selected first install did not defer to the disjoint journal's owner: %s", refused.stderr)
			}
			checkDisjointRefusal(t, project, diagnostic["message"].(string))
			project.assertUnchanged(snapshot, "selected install beside a disjoint journal")
			github.ResetRequests()
			recovered := project.run(cli.ExitOperational, "realize", "--json")
			status, _ := journeyEnvelope(t, recovered.stderr)["result"].(map[string]any)
			if status["rolledBack"] != true || len(github.Requests()) != 0 {
				t.Fatalf("owner did not recover the journal offline: %s", recovered.stderr)
			}
			assertProjectAbsent(t, project, "native.txt")
			assertProjectAbsent(t, project, journalPath)
			project.run(0, install...)
			project.run(0, "realize")
			got := readProjectFile(t, project, "AGENTS.md")
			if !strings.Contains(got, "alpha 1.0.0\n") || strings.Contains(got, "beta 1.0.0\n") || strings.Contains(got, "root 1.0.0\n") {
				t.Fatalf("owner retry did not realize only alpha: %s", got)
			}
		})
	}

	t.Run("ordinary setup leaves a disjoint journal alone", func(t *testing.T) {
		for _, args := range [][]string{
			{"init", "--agent", "codex", "--freshness", "none", "--non-interactive"},
			{"install", source, "--agent", "codex", "--freshness", "none", "--non-interactive", "--lock-only"},
		} {
			project := newJourneyProject(t, github)
			putDisjoint(t, project)
			project.run(0, args...)
			assertProjectFile(t, project, "native.txt", native, 0o640)
			assertProjectFile(t, project, journalPath, disjoint, 0o640)
			assertProjectFile(t, project, claimPath, "borrowed claim\n", 0o640)
			assertProjectFile(t, project, transactionDir+"/.staging-borrowed/marker", "borrowed staging\n", 0o640)
		}
	})

	t.Run("idle claim and staging do not occupy the journal slot", func(t *testing.T) {
		project := newJourneyProject(t, github)
		reverify2Put(t, project.root, claimPath, "borrowed claim\n", 0o640)
		reverify2Put(t, project.root, transactionDir+"/.staging-borrowed/marker", "borrowed staging\n", 0o640)
		project.run(0, install...)
		assertProjectFile(t, project, claimPath, "borrowed claim\n", 0o640)
		assertProjectFile(t, project, transactionDir+"/.staging-borrowed/marker", "borrowed staging\n", 0o640)
	})

	t.Run("a configured install cannot acknowledge another writer's images", func(t *testing.T) {
		project := newJourneyProject(t, github)
		project.run(0, install...)
		lockBody := readProjectFile(t, project, dependency.LockFilename)
		root, err := os.OpenRoot(project.root)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		release, err := realize.ClaimRootStateMutation(root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if release != nil {
				if err := release(); err != nil {
					t.Error(err)
				}
			}
		}()
		assertBusy := func(args ...string) {
			t.Helper()
			snapshot := project.snapshot()
			refused := project.runContending(cli.ExitOperational, append(args, "--json")...)
			if journeyError(t, refused.stderr)["code"] != cli.CodeTransactionBusy {
				t.Fatalf("configured install ignored the publication claim: %s", refused.stderr)
			}
			project.assertUnchanged(snapshot, "configured install with a held claim")
		}
		assertBusy("install", source+"#alpha", "--if-missing")
		if err := root.Remove(dependency.LockFilename); err != nil {
			t.Fatal(err)
		}
		assertBusy("install", source+"#beta")
		assertBusy("install", source+"#beta", "--if-missing")
		if err := root.WriteFile(dependency.LockFilename, []byte(lockBody), 0o644); err != nil {
			t.Fatal(err)
		}
		err = release()
		release = nil
		if err != nil {
			t.Fatal(err)
		}
		project.run(0, "install", source+"#beta", "--if-missing")
		if state := loadJourneyState(t, project); len(state.Project.Dependencies) != 2 || len(state.Lock.Dependencies) != 2 {
			t.Fatalf("acknowledged retry did not retain both dependency rows: %#v", state)
		}
	})

	t.Run("lock edit during first-install resolution", func(t *testing.T) {
		project := newJourneyProject(t, github)
		reverify2Put(t, project.root, dependency.LockFilename, "schemaVersion: 2\n# Existing lock.\n", 0o640)
		var edited map[string]string
		refused := runSelectedInstallWithObserver(t, project, source+"#alpha", cli.ExitOperational, func(request *http.Request) {
			if request.URL.Host == journeyCodeloadHost {
				if err := os.Chmod(project.path(dependency.LockFilename), 0o600); err != nil {
					t.Fatal(err)
				}
				edited = project.snapshot()
			}
		})
		if edited == nil || !strings.Contains(refused.stderr, "state changed concurrently at "+dependency.LockFilename) {
			t.Fatalf("selected commit ignored a changed lock mode: %s", refused.stderr)
		}
		project.assertUnchanged(edited, "first install with an edited lock")
	})

	t.Run("a competing install publishes during resolution", func(t *testing.T) {
		project := newJourneyProject(t, github)
		var configured map[string]string
		refused := runSelectedInstallWithObserver(t, project, source+"#alpha", cli.ExitOperational, func(request *http.Request) {
			if request.URL.Host == journeyCodeloadHost {
				project.run(0, "install", source+"#beta", "--agent", "cursor", "--freshness", "none", "--non-interactive")
				reverify2Put(t, project.root, dependency.LockFilename, readProjectFile(t, project, dependency.LockFilename)+"# Keep this comment.\n", 0o640)
				if err := os.Chmod(project.path(dependency.LockFilename), 0o640); err != nil {
					t.Fatal(err)
				}
				configured = project.snapshot()
			}
		})
		if configured == nil || !strings.Contains(refused.stderr, "project dependency state changed concurrently") {
			t.Fatalf("selected first install did not report the changed project: %s", refused.stderr)
		}
		project.assertUnchanged(configured, "selected first install after project state changed")
		retry := project.run(cli.ExitUsage, install...)
		if !strings.Contains(retry.stderr, "saved agents cursor") {
			t.Fatalf("retry did not explain the concurrent selection: %s", retry.stderr)
		}
		project.assertUnchanged(configured, "retry with conflicting agent flags")
		project.run(0, "install", source+"#alpha", "--non-interactive", "--lock-only")
		state := loadJourneyState(t, project)
		if !slices.Equal(state.Project.Agents, []string{"cursor"}) || len(state.Project.Dependencies) != 2 || len(state.Lock.Dependencies) != 2 {
			t.Fatalf("retry dropped a declaration or lock row: %#v", state)
		}
		for i, selector := range []string{"#alpha", "#beta"} {
			if state.Project.Dependencies[i].Source != source+selector || state.Lock.Dependencies[i].Source != source+selector {
				t.Fatalf("retry did not preserve the matching sibling rows: %#v", state)
			}
		}
	})

	recovered := project.run(cli.ExitOperational, "realize", "--json")
	status, _ := journeyEnvelope(t, recovered.stderr)["result"].(map[string]any)
	if status["rolledBack"] != true || status["plan"] != nil {
		t.Fatalf("realization did not report the completed rollback separately: %s", recovered.stderr)
	}
	project.run(0, install...)
	state := loadJourneyState(t, project)
	if !slices.Equal(state.Project.Agents, []string{"codex"}) || state.Project.Freshness != "none" ||
		len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != source+"#alpha" ||
		len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Source != source+"#alpha" {
		t.Fatalf("first selected install produced unexpected state: %#v", state)
	}
	project.run(0, "realize")
	if body := readProjectFile(t, project, "AGENTS.md"); !strings.Contains(body, "alpha 1.0.0\n") {
		t.Fatalf("first selected install did not realize alpha: %s", body)
	}

	installed := project.snapshot()
	configured := project.run(1, "install", source+"#missing", "--non-interactive", "--json")
	if got := journeyError(t, configured.stderr)["message"]; got != missingMessage {
		t.Fatalf("diagnostic changed between fresh and existing projects: %q != %q", got, missingMessage)
	}
	project.assertUnchanged(installed, "missing plugin in existing project")

	t.Run("refuse invalid notation before and after setup", func(t *testing.T) {
		tests := []struct {
			name, operand, diagnostic string
			exit                      int
			ifMissing                 bool
		}{
			{name: "invalid selector", operand: source + "#Bad-Slug", diagnostic: "invalid source", exit: 2},
			{name: "empty selector with if-missing", operand: source + "#", diagnostic: "invalid source", exit: 2, ifMissing: true},
			{name: "invalid version", operand: source + "@v1..v2", diagnostic: "invalid requested policy", exit: 1},
			{name: "read-only vendor source", operand: "vendor:example/team-plugins", diagnostic: "cannot mutate vendored dependency", exit: 2},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				github.ResetRequests()
				project := newJourneyProject(t, github)
				args := []string{"install", test.operand, "--agent", "cursor", "--freshness", "install", "--non-interactive"}
				if test.ifMissing {
					args = append(args, "--if-missing")
				}
				before := project.snapshot()
				fresh := project.run(test.exit, args...)
				if !strings.Contains(fresh.stderr, test.diagnostic) {
					t.Fatalf("install diagnostic = %q, want %q", fresh.stderr, test.diagnostic)
				}
				project.assertUnchanged(before, "invalid source in an unconfigured project")

				project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
				before = project.snapshot()
				if existing := project.run(test.exit, args...); existing.stderr != fresh.stderr {
					t.Fatalf("existing project diagnostic = %q, want %q", existing.stderr, fresh.stderr)
				}
				project.assertUnchanged(before, "invalid source in a configured project")
				if requests := github.Requests(); len(requests) != 0 {
					t.Fatalf("invalid source made GitHub requests: %v", requests)
				}
			})
		}
	})

	t.Run("bare reconcile checks transaction and state", func(t *testing.T) {
		install := []string{"install", source + "#alpha", "--agent", "codex", "--freshness", "none", "--non-interactive", "--lock-only"}
		seed := newJourneyProject(t, github)
		seed.run(0, install...)
		var edits []realize.FileTransactionEdit
		for _, path := range []string{dependency.ProjectFilename, dependency.LockFilename} {
			edits = append(edits, realize.FileTransactionEdit{Path: path, Operation: "splice", BeforeAbsent: true,
				After: []byte(readProjectFile(t, seed, path)), AfterMode: 0o644})
		}
		assertAcknowledged := func(t *testing.T, run journeyRun) {
			t.Helper()
			result := journeyResult(t, run.stdout)
			locks, _ := result["dependencies"].([]any)
			if result["changed"] != false || len(locks) != 1 || locks[0].(map[string]any)["source"] != source+"#alpha" {
				t.Fatalf("bare install did not acknowledge the unchanged selector: %s", run.stdout)
			}
		}
		interrupted := errors.New("stop before selected journal retirement")
		for _, outcome := range []struct {
			name string
			err  error
		}{{name: "commit"}, {name: "rollback", err: interrupted}} {
			t.Run(outcome.name, func(t *testing.T) {
				project := newJourneyProject(t, github)
				before := project.snapshot()
				err := realize.ApplyFileTransactionWithHooks(project.root, edits, func() error {
					published := project.snapshot()
					refused := project.runContending(cli.ExitOperational, "install", "--json")
					if journeyError(t, refused.stderr)["code"] != cli.CodeTransactionBusy || refused.stdout != "" {
						t.Fatalf("bare install acknowledged state under the writer's claim: %s", refused.output())
					}
					assertAcknowledged(t, project.run(0, "install", "--dry-run", "--json", "--lock-only"))
					project.assertUnchanged(published, "bare installs before selected journal retirement")
					return outcome.err
				}, realize.FileTransactionHooks{})
				if !errors.Is(err, outcome.err) {
					t.Fatalf("selected publication = %v, want %v", err, outcome.err)
				}
				if outcome.err != nil {
					project.assertUnchanged(before, "rolled-back selected publication")
					project.run(0, install...)
				}
				committed := project.snapshot()
				assertAcknowledged(t, project.run(0, "install", "--json", "--lock-only"))
				project.assertUnchanged(committed, "quiescent bare reconcile")
				state := loadJourneyState(t, project)
				if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != source+"#alpha" ||
					len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Source != source+"#alpha" {
					t.Fatalf("acknowledged selector is missing its declaration or lock: %#v", state)
				}
			})
		}

		for _, path := range []string{dependency.ProjectFilename, dependency.LockFilename} {
			t.Run("edited during resolution: "+path, func(t *testing.T) {
				project := newJourneyProject(t, github)
				project.run(0, install...)
				var edited map[string]string
				refused := runSelectedInstallWithObserver(t, project, "", cli.ExitOperational, func(*http.Request) {
					if edited == nil {
						if err := os.Chmod(project.path(path), 0o640); err != nil {
							t.Fatal(err)
						}
						edited = project.snapshot()
					}
				})
				if edited == nil || refused.stdout != "" || !strings.Contains(refused.stderr, "state changed concurrently at "+path) {
					t.Fatalf("bare install did not reject a changed snapshot: %s", refused.output())
				}
				project.assertUnchanged(edited, "bare install with a stale before-image")
			})
		}
	})
}

type selectedInstallTransport func(*http.Request) (*http.Response, error)

func (transport selectedInstallTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func runSelectedInstallWithObserver(t *testing.T, project *journeyProject, source string, want int, observe func(*http.Request)) journeyRun {
	t.Helper()
	transport := project.github.Transport()
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: selectedInstallTransport(func(request *http.Request) (*http.Response, error) {
		observe(request)
		return transport.RoundTrip(request)
	})}))
	var stdout, stderr bytes.Buffer
	args := []string{"install", "--non-interactive", "--json", "--project", project.root}
	if source != "" {
		args = append([]string{"install", source, "--agent", "codex", "--freshness", "none"}, args[1:]...)
	}
	exit := runWith(client, strings.NewReader(""), &stdout, &stderr, args)
	if exit != want {
		t.Fatalf("acr install %s exit = %d, want %d\nstdout: %s\nstderr: %s", source, exit, want, &stdout, &stderr)
	}
	project.github.AssertNoUnknownRequests(t)
	return journeyRun{args: args, stdout: stdout.String(), stderr: stderr.String(), exit: exit}
}

func TestSelectedGitHubPluginMissingRootAndCommitPin(t *testing.T) {
	const repository = "example/team-plugins"
	const source = "github:" + repository
	github := newJourneyGitHub(t)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	commit := journeyCommit(repository, "1.0.0")
	files := slices.DeleteFunc(selectedPluginFiles(repository, "1.0.0"), func(file journeyFile) bool {
		return !strings.HasPrefix(file.path, "plugins/")
	})
	// A differently cased directory does not satisfy the lowercase selector.
	for i := range files {
		files[i].path = strings.Replace(files[i].path, "plugins/alpha/", "plugins/Alpha/", 1)
	}
	files = append(files,
		journeyFile{path: "plugins/file", body: "This is a regular file.\n"},
		journeyFile{path: "plugins/incomplete/agent-plugin.yaml", body: journeyManifest(repository, "1.0.0")},
	)
	archive := journeyGitHubArchive(t, journeyArchiveRoot(repository, commit), commit, files)
	github.PublishSource(repository, "v1.0.0", commit, archive)
	before := project.snapshot()
	for _, test := range []struct{ suffix, diagnostic string }{
		{"", "agent-plugin.yaml"},
		{"#alpha", "agent-plugin.yaml"},
		{"#missing", "agent-plugin.yaml"},
		{"#file", "must be a directory"},
		{"#incomplete", "rules/boundaries.md"},
	} {
		run := project.run(1, "install", source+test.suffix+"@"+commit[:7], "--non-interactive")
		if !strings.Contains(run.stderr, test.diagnostic) {
			t.Fatalf("missing or incomplete package for %s%s was not diagnosed: %s", source, test.suffix, run.stderr)
		}
		if test.suffix == "#incomplete" && !strings.Contains(run.stderr, `validate downloaded "github:example/team-plugins#incomplete" package:`) {
			t.Fatalf("validation diagnostic did not name the selected plugin: %s", run.stderr)
		}
		project.assertUnchanged(before, "missing or incomplete package at the exact package root")
	}
	for _, candidate := range []string{source + "#", source + "#bad_slug", source + "#Beta", "vendor:example/team-plugins#beta"} {
		run := project.run(2, "install", candidate, "--non-interactive")
		if !strings.Contains(run.stderr, "invalid source") {
			t.Fatalf("invalid selector %s was not diagnosed: %s", candidate, run.stderr)
		}
		project.assertUnchanged(before, "invalid plugin selector")
	}
	project.run(0, "install", repository+"#beta@"+commit[:7], "--non-interactive")
	project.run(0, "realize")
	locked := loadJourneyState(t, project).Lock.Dependencies[0]
	if locked.Kind != dependency.ResolutionCommit || locked.Commit != commit || locked.Tag != "" || locked.ReleaseID != 0 || github.RequestCount("/releases") != 0 {
		t.Fatalf("selected commit pin invented a release: %#v, requests %v", locked, github.Requests())
	}

	corrected := journeyCommit(repository, "2.0.0")
	archive = journeyGitHubArchive(t, journeyArchiveRoot(repository, corrected), corrected, selectedPluginFiles(repository, "2.0.0"))
	github.SeedRelease(repository, "v2.0.0", corrected, archive)
	before = project.snapshot()
	longSelector := strings.Repeat("p", 230)
	for _, test := range []struct{ selector, preview string }{
		{"alpha", "plugins/alpha/agent-plugin.yaml"},
		{longSelector, "plugins/" + longSelector[:128-len("plugins/")] + "...[truncated]"},
	} {
		args := []string{"install", source + "#" + test.selector + "@" + commit[:7], "--non-interactive"}
		plain := project.run(1, args...)
		project.assertUnchanged(before, "missing manifest on the old pin in text mode")
		structured := project.run(1, append(args, "--json")...)
		project.assertUnchanged(before, "missing manifest on the old pin in JSON mode")
		if plain.stdout != "" || structured.stdout != "" {
			t.Fatalf("missing manifest wrote to stdout: text %q, JSON %q", plain.stdout, structured.stdout)
		}
		failure := journeyError(t, structured.stderr)
		message, _ := failure["message"].(string)
		want := fmt.Sprintf("downloaded archive is missing the selected plugin manifest %q. Retry with a commit or release that contains a regular file at plugins/<selector>/agent-plugin.yaml. Use the full selector from your install command in place of <selector>", test.preview)
		if failure["code"] != "dependency_operation_failed" || !strings.Contains(message, want) {
			t.Fatalf("JSON error = %v, want dependency_operation_failed with %q", failure, want)
		}
		if plain.stderr != humanDiagnostic("install", message) {
			t.Fatalf("text diagnostic %q differs from JSON message %q", plain.stderr, message)
		}
	}
	project.run(0, "install", source+"#alpha@"+corrected, "--non-interactive")
	project.run(0, "realize")
	if body := readProjectFile(t, project, "AGENTS.md"); !strings.Contains(body, "alpha 2.0.0\n") {
		t.Fatalf("corrected pin did not realize alpha: %s", body)
	}
}

func selectedPluginFiles(repository, version string) []journeyFile {
	var files []journeyFile
	for _, name := range []string{"root", "alpha", "beta"} {
		prefix := ""
		if name != "root" {
			prefix = "plugins/" + name + "/"
		}
		payload := name + " " + version + "\n"
		files = append(files,
			journeyFile{path: prefix + "agent-plugin.yaml", body: journeyManifest(repository, version)},
			journeyFile{path: prefix + "rules/boundaries.md", body: payload},
			journeyFile{path: prefix + "rules/scoped.md", body: payload},
			journeyFile{path: prefix + "skills/advocate/SKILL.md", body: "---\nname: advocate\ndescription: A synthetic skill.\n---\n" + payload},
			journeyFile{path: prefix + "hooks/session-start.sh", body: fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", strings.TrimSpace(payload)), executable: true},
		)
	}
	return files
}
