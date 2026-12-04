package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const (
	tesslFixtureSource = "tessl:acme/demo"
	tesslFixturePin    = tesslFixtureSource + "@1.2.3"
	tesslFixtureURL    = "https://api.tessl.io/v1/plugins/acme/demo/versions/1.2.3/files"
	tesslNativeSkill   = ".codex/skills/acr____tessl__acme__demo__advocate/"
)

type tesslJourneyRegistry struct {
	archive []byte
	calls   []string
	status  int
}

func newTesslJourneyRegistry(t *testing.T) *tesslJourneyRegistry {
	t.Helper()
	registry := &tesslJourneyRegistry{}
	original := http.DefaultTransport
	http.DefaultTransport = registry
	t.Cleanup(func() { http.DefaultTransport = original })
	registry.seed(t, tesslJourneyFiles())
	return registry
}

func (registry *tesslJourneyRegistry) RoundTrip(req *http.Request) (*http.Response, error) {
	media := req.Header.Get("Accept")
	registry.calls = append(registry.calls, media+" "+req.URL.String())
	if req.URL.String() != tesslFixtureURL || media != "application/gzip" ||
		req.Method != http.MethodGet || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
		return nil, fmt.Errorf("unexpected public Tessl request: %s %s (Accept %q)", req.Method, req.URL, media)
	}
	status := http.StatusOK
	if registry.status != 0 {
		status = registry.status
	}
	return &http.Response{
		StatusCode: status, Body: io.NopCloser(bytes.NewReader(registry.archive)),
		Header: http.Header{"Content-Type": []string{media}},
	}, nil
}

func (registry *tesslJourneyRegistry) seed(t *testing.T, files []ffaTarEntry) {
	t.Helper()
	registry.archive = ffaArchive(t, files)
}

func tesslJourneyFiles() []ffaTarEntry {
	return []ffaTarEntry{
		{name: ".tessl-plugin/plugin.json", kind: tar.TypeReg, body: `{"name":"acme/demo","version":"1.2.3","rules":["rules/boundaries.md"],"skills":["skills/advocate"]}`},
		{name: "tile.json", kind: tar.TypeReg, body: `{"name":"acme/demo","version":"1.2.3","rules":{"boundaries":{"rules":"rules/boundaries.md"}},"skills":{"advocate":{"path":"skills/advocate/SKILL.md"}}}`},
		{name: "rules/boundaries.md", kind: tar.TypeReg, body: "---\nalwaysApply: true\n---\n# Tessl boundary\n"},
		{name: "skills/advocate/SKILL.md", kind: tar.TypeReg, body: "---\nname: advocate\ndescription: Example skill.\n---\nRead references/guide.md.\n"},
		{name: "skills/advocate/references/guide.md", kind: tar.TypeReg, body: "Tessl guide\n"},
		{name: "skills/advocate/scripts/read.sh", kind: tar.TypeReg, mode: 0o755, body: "#!/bin/sh\nset -eu\nprintf 'read\\n'\n"},
		{name: "README.md", kind: tar.TypeReg, body: "Unprojected metadata\n"},
	}
}

func TestCLITesslExactMixedSourceJourney(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	github := newInProcessJourneyGitHub(t)
	gitPkg := newJourneyPackage(t, "acme/demo", "1.2.3")
	github.SeedRelease(gitPkg.fullName, gitPkg.tag, gitPkg.commit, gitPkg.archive)
	project := newJourneyProject(t, github)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 2\nagents: [codex]\nfreshness: none\n", 0o644)
	project.run(0, "install", gitPkg.source+"@"+gitPkg.tag)
	preview := project.run(0, "install", tesslFixturePin, "--dry-run")
	if !strings.Contains(preview.output(), "Would pin the observed public Tessl snapshot") {
		t.Fatalf("missing human pin notice: %s", preview.output())
	}
	install := project.run(0, "install", tesslFixturePin, "--json")
	for _, token := range []string{"tessl_snapshot_pin", "Pinned the observed public Tessl snapshot", "did not provide an authenticated content digest"} {
		if !strings.Contains(install.output(), token) {
			t.Fatalf("missing %q in install result: %s", token, install.output())
		}
	}
	row := npmJourneyLock(t, project, tesslFixtureSource)
	if row.Requested != "1.2.3" || row.PackageVersion != row.Requested || row.Kind != dependency.ResolutionVersion ||
		!strings.HasPrefix(row.ContentHash, "sha256:") || row.Commit != "" || row.ReleaseID != 0 || row.Tag != "" {
		t.Fatalf("invalid exact Tessl lock: %+v", row)
	}
	// Seed the blank replay before tracking records ownership of native files.
	replay := newJourneyProject(t, github)
	for _, name := range []string{dependency.ProjectFilename, dependency.LockFilename} {
		reverify2Put(t, replay.root, name, readProjectFile(t, project, name), 0o644)
	}
	project.run(0, "realize", "--track")
	settled := project.snapshot()
	assertProjectFile(t, project, tesslNativeSkill+"references/guide.md", "Tessl guide\n", 0o644)
	assertProjectFile(t, project, tesslNativeSkill+"scripts/read.sh", tesslJourneyFiles()[5].body, 0o755)
	assertProjectAbsent(t, project, "README.md")
	rules := readProjectFile(t, project, "AGENTS.md")
	if !strings.Contains(rules, "source="+tesslFixtureSource+" ") || !strings.Contains(rules, "source="+gitPkg.source+" ") {
		t.Fatalf("expected separate rule markers: %s", rules)
	}
	state, err := dependency.LoadState(project.root)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil || ledger.SchemaVersion != 6 || state.Lock.SchemaVersion != 10 || state.Project.SchemaVersion != 12 {
		t.Fatalf("wrong Tessl schema grade: %d/%d/%d, %v", state.Project.SchemaVersion, state.Lock.SchemaVersion, ledger.SchemaVersion, err)
	}
	calls := len(registry.calls)
	for _, draft := range []struct {
		file, from, to, want string
	}{
		{dependency.ProjectFilename, "schemaVersion: 12", "schemaVersion: 11", "set schemaVersion 12"},
		{dependency.LockFilename, "schemaVersion: 10", "schemaVersion: 9", "set schemaVersion 10"},
		{dependency.LockFilename, "schemaVersion: 6", "schemaVersion: 5", "set schemaVersion 6"},
		{dependency.LockFilename, "packageVersion: 1.2.3", "packageVersion: 1.2.4", "exact version and its observed content hash"},
	} {
		valid := readProjectFile(t, project, draft.file)
		// The GitHub and Tessl version fields are both 1.2.3. Apply the
		// final case only to the Tessl row.
		offset := 0
		if strings.HasPrefix(draft.from, "packageVersion:") {
			offset = strings.Index(valid, "source: "+tesslFixtureSource)
		}
		if offset < 0 || !strings.Contains(valid[offset:], draft.from) {
			t.Fatalf("fixture missing %q in %s", draft.from, draft.file)
		}
		reverify2Put(t, project.root, draft.file, valid[:offset]+strings.Replace(valid[offset:], draft.from, draft.to, 1), 0o644)
		before := project.snapshot()
		if got := project.run(cli.ExitOperational, "realize"); !strings.Contains(got.output(), draft.want) {
			t.Fatalf("under-stamped or inconsistent Tessl state not refused: %s", got.output())
		}
		project.assertUnchanged(before, "invalid Tessl state")
		reverify2Put(t, project.root, draft.file, valid, 0o644)
	}
	project.run(0, "install", tesslFixturePin, "--if-missing")
	project.run(0, "update", tesslFixtureSource)
	project.run(0, "outdated")
	project.run(0, "verify")
	if len(registry.calls) != calls {
		t.Fatalf("immutable operations unexpectedly contacted Tessl: %v", registry.calls[calls:])
	}
	project.assertUnchanged(settled, "offline Tessl operations")

	files := tesslJourneyFiles()
	slices.Reverse(files)
	registry.seed(t, files)
	project.run(0, "install", tesslFixturePin)
	project.run(0, "check")
	project.assertUnchanged(settled, "repacked Tessl snapshot")
	replay.run(0, "realize")
	assertProjectFile(t, replay, tesslNativeSkill+"references/guide.md", "Tessl guide\n", 0o644)
	if got := readProjectFile(t, replay, "AGENTS.md"); got != rules {
		t.Fatalf("clean replay changed realized rules: %s", got)
	}

	slices.Reverse(files)
	files[5].mode = 0o644
	registry.seed(t, files)
	if got := project.run(cli.ExitOperational, "check"); !strings.Contains(got.output(), "same-version Tessl content drift") {
		t.Fatalf("changed script mode not refused: %s", got.output())
	}
	project.assertUnchanged(settled, "Tessl mode drift refusal")
	files = tesslJourneyFiles()
	slices.Reverse(files)
	files[0].body = "Same version, different unprojected file.\n"
	registry.seed(t, files)
	for _, args := range [][]string{{"install", tesslFixturePin}, {"realize"}, {"check"}} {
		got := project.run(cli.ExitOperational, args...)
		if !strings.Contains(got.output(), "same-version Tessl content drift") {
			t.Fatalf("missing drift refusal for %v: %s", args, got.output())
		}
		project.assertUnchanged(settled, "Tessl drift refusal")
	}
	project.run(0, "uninstall", tesslFixtureSource)
	assertProjectAbsent(t, project, tesslNativeSkill+"SKILL.md")
	gitGuide := nativeSkillDirectory(".codex", gitPkg.fullName, "advocate") + "/references/guide.md"
	assertProjectFile(t, project, gitGuide, gitPkg.body(t, "skills/advocate/references/guide.md"), 0o644)
	if got := readProjectFile(t, project, "AGENTS.md"); strings.Contains(got, "source="+tesslFixtureSource+" ") || !strings.Contains(got, "source="+gitPkg.source+" ") {
		t.Fatalf("uninstall changed the wrong rule ownership: %s", got)
	}
}

func TestCLITesslDiscoversAndRealizesDocumentedArtifacts(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	const plainRule = "# Tessl boundary\n\nKeep request validation enabled.\n"
	for _, tc := range []struct {
		name, declarations string
		wantRule           bool
	}{
		{"explicit directories", `,"skills":"./skills/","rules":"./rules/"`, true},
		{"explicit path lists", `,"skills":["./skills/advocate"],"rules":["./rules/boundaries.md"]`, true},
		{"omitted rules", `,"skills":"./skills/"`, true},
		{"omitted skills", `,"rules":"./rules/"`, true},
		{"both omitted", "", true},
		{"explicit empty rules", `,"rules":[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tesslJourneyFiles()
			files[0].body = `{"name":"acme/demo","version":"1.2.3","description":"Example public plugin"` + tc.declarations + `}`
			files[2].body = plainRule
			registry.seed(t, slices.Delete(files, 1, 2)) // Modern plugin without a legacy tile manifest.
			project := newJourneyProject(t, nil)
			reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 2\nagents: [codex]\nfreshness: none\n", 0o644)
			project.run(0, "install", tesslFixturePin)
			project.run(0, "realize", "--track")
			project.run(0, "verify")
			assertProjectFile(t, project, tesslNativeSkill+"references/guide.md", "Tessl guide\n", 0o644)
			if tc.wantRule {
				if got := readProjectFile(t, project, "AGENTS.md"); !strings.Contains(got, plainRule) || strings.Contains(got, "Apply only when a working path matches") {
					t.Fatalf("plain rule not realized as always-on Codex guidance: %s", got)
				}
			} else {
				assertProjectAbsent(t, project, "AGENTS.md")
			}
		})
	}
}

func TestCLITesslRefusesInvalidOrIncompletePublications(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 2\nagents: [codex]\nfreshness: none\n", 0o644)
	before := project.snapshot()
	for _, source := range []string{tesslFixtureSource, tesslFixtureSource + "@latest", tesslFixtureSource + "@^1.2.3", tesslFixtureSource + "@1.2"} {
		project.run(cli.ExitUsage, "install", source)
	}
	project.run(cli.ExitUsage, "install", tesslFixturePin, "--hold")
	if len(registry.calls) != 0 {
		t.Fatalf("invalid requests contacted registry: %v", registry.calls)
	}
	for _, tc := range []struct {
		name, diagnostic string
		mutate           func([]ffaTarEntry) []ffaTarEntry
	}{
		{"wrong name", "exact requested name", func(files []ffaTarEntry) []ffaTarEntry {
			files[0].body = strings.Replace(files[0].body, "acme/demo", "acme/other", 1)
			return files
		}},
		{"wrong version", "exact requested name", func(files []ffaTarEntry) []ffaTarEntry {
			files[1].body = strings.Replace(files[1].body, "1.2.3", "1.2.4", 1)
			return files
		}},
		{"missing skill", "exact SKILL.md", func(files []ffaTarEntry) []ffaTarEntry {
			return slices.Delete(files, 3, 4)
		}},
		{"unsupported hooks", "hooks and nativeHooks are not supported", func(files []ffaTarEntry) []ffaTarEntry {
			files[0].body = strings.TrimSuffix(files[0].body, "}") + `,"hooks":{"SessionStart":[]}}`
			return files
		}},
		{"implicit MCP servers", "bundled Tessl MCP servers are not supported", func(files []ffaTarEntry) []ffaTarEntry {
			return append(files, ffaTarEntry{name: ".mcp.json", kind: tar.TypeReg, body: `{"mcpServers":{"demo":{"command":"demo"}}}`})
		}},
		{"unmappable rule scope", "uses activation that ACR cannot preserve", func(files []ffaTarEntry) []ffaTarEntry {
			files[2].body = "---\nalwaysApply: false\napplyTo: 'docs/** — only during release'\n---\n# Tessl boundary\n"
			return files
		}},
		{"unsupported rule metadata", "unsupported activation metadata", func(files []ffaTarEntry) []ffaTarEntry {
			files[2].body = "---\nalwaysApply: true\nrequires: [review]\n---\n# Tessl boundary\n"
			return files
		}},
		{"unclosed rule metadata", "has no closing marker", func(files []ffaTarEntry) []ffaTarEntry {
			files[2].body = "---\nalwaysApply: false\n# Tessl boundary\n"
			return files
		}},
		{"unsafe manifest path", "distribution path", func(files []ffaTarEntry) []ffaTarEntry {
			files[0].body = strings.Replace(files[0].body, "rules/boundaries.md", "./rules/../boundaries.md", 1)
			return files
		}},
		{"archive dot prefix", "normalized path", func(files []ffaTarEntry) []ffaTarEntry {
			files[2].name = "./rules/boundaries.md"
			return files
		}},
		{"unsafe path", "path", func(files []ffaTarEntry) []ffaTarEntry {
			return append(files, ffaTarEntry{name: "assets/../../outside", kind: tar.TypeReg, body: "escape"})
		}},
		{"symlink", "regular file or directory", func(files []ffaTarEntry) []ffaTarEntry {
			return append(files, ffaTarEntry{name: "outside", kind: tar.TypeSymlink, link: "../outside"})
		}},
		{"case collision", "conflicts", func(files []ffaTarEntry) []ffaTarEntry {
			return append(files, ffaTarEntry{name: "readme.md", kind: tar.TypeReg, body: "alias"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subproject := *project
			subproject.t = t
			registry.seed(t, tc.mutate(tesslJourneyFiles()))
			if got := subproject.run(cli.ExitOperational, "install", tesslFixturePin); !strings.Contains(got.output(), tc.diagnostic) {
				t.Fatalf("missing %q: %s", tc.diagnostic, got.output())
			}
			subproject.assertUnchanged(before, "refused Tessl publication")
		})
	}
	registry.seed(t, tesslJourneyFiles())
	registry.status = http.StatusNotFound
	if got := project.run(cli.ExitOperational, "install", tesslFixturePin); !strings.Contains(got.output(), "exact version is public") {
		t.Fatalf("missing unavailable publication error: %s", got.output())
	}
	project.assertUnchanged(before, "unavailable or incomplete Tessl snapshot")
}

func TestCLITesslMissingLockRequiresTargetedInstall(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 12\nagents: [codex]\nfreshness: none\ndependencies:\n  - source: tessl:acme/demo\n    requested: 1.2.3\n", 0o644)
	before := project.snapshot()
	for _, args := range [][]string{{"install"}, {"install", tesslFixturePin, "--if-missing"}, {"update", tesslFixtureSource}} {
		got := project.run(cli.ExitOperational, args...)
		if !strings.Contains(got.output(), "has no content pin") {
			t.Fatalf("missing explicit install remedy: %s", got.output())
		}
		project.assertUnchanged(before, "no trust on unattended Tessl paths")
	}
	if len(registry.calls) != 0 {
		t.Fatalf("missing pin triggered a network request: %v", registry.calls)
	}
	project.run(0, "install", tesslFixturePin)
}
