package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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
	tesslVersionURL    = "https://api.tessl.io/v1/plugins/acme/demo/versions"
	tesslFixtureURL    = tesslVersionURL + "/1.2.3/files"
	tesslNativeSkill   = ".codex/skills/acr____tessl__acme__demo__advocate/"
)

type tesslJourneyRegistry struct {
	archive       []byte
	other         []byte
	calls         []string
	status        int
	listingStatus int
	pages         map[string]string
	byVersion     map[string][]byte
}

func newTesslJourneyRegistry(t *testing.T) *tesslJourneyRegistry {
	t.Helper()
	registry := &tesslJourneyRegistry{pages: make(map[string]string), byVersion: make(map[string][]byte)}
	original := http.DefaultTransport
	http.DefaultTransport = registry
	t.Cleanup(func() { http.DefaultTransport = original })
	registry.seed(t, tesslJourneyFiles())
	return registry
}

func (registry *tesslJourneyRegistry) RoundTrip(req *http.Request) (*http.Response, error) {
	media := req.Header.Get("Accept")
	registry.calls = append(registry.calls, media+" "+req.URL.String())
	if req.Method != http.MethodGet || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
		return nil, fmt.Errorf("unexpected public Tessl request: %s %s (Accept %q)", req.Method, req.URL, media)
	}
	status := http.StatusOK
	endpoint, _, _ := strings.Cut(req.URL.String(), "?")
	var contents []byte
	switch {
	case endpoint == tesslVersionURL && media == "application/json":
		query := req.URL.Query()
		if query.Get("sort") != "-version" || query.Has("includeArchived") || query.Has("page[before]") {
			return nil, fmt.Errorf("unexpected Tessl listing query: %s", req.URL.RawQuery)
		}
		if registry.listingStatus != 0 {
			status = registry.listingStatus
			break
		}
		body, ok := registry.pages[query.Get("page[after]")]
		if !ok {
			return nil, fmt.Errorf("no Tessl page fixture for %s", req.URL)
		}
		contents = []byte(body)
	case req.URL.Path == "/v1/plugins/acme/other/versions/1.2.3/files":
		contents = registry.other
	case req.URL.String() == tesslFixtureURL && media == "application/gzip":
		contents = registry.archive
		if registry.status != 0 {
			status = registry.status
		}
	case strings.HasPrefix(req.URL.String(), tesslVersionURL+"/") && strings.HasSuffix(req.URL.Path, "/files") && media == "application/gzip":
		version := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/v1/plugins/acme/demo/versions/"), "/files")
		contents = registry.byVersion[version]
		if contents == nil {
			status = http.StatusForbidden
		}
	default:
		return nil, fmt.Errorf("unexpected public Tessl request: %s %s (Accept %q)", req.Method, req.URL, media)
	}
	return &http.Response{
		StatusCode: status, Body: io.NopCloser(bytes.NewReader(contents)),
		Header: http.Header{"Content-Type": []string{media}},
	}, nil
}

func (registry *tesslJourneyRegistry) seedVersion(t *testing.T, version string) {
	t.Helper()
	files := tesslJourneyFiles()
	for index := range 2 {
		files[index].body = strings.Replace(files[index].body, "1.2.3", version, 1)
	}
	registry.byVersion[version] = ffaArchive(t, files)
}

func tesslStablePage(versions ...string) string {
	entries := make([]string, 0, len(versions))
	for _, version := range versions {
		entries = append(entries, fmt.Sprintf(`{"attributes":{"version":%q,"prerelease":null,"archived":false}}`, version))
	}
	return `{"links":{"next":null},"data":[` + strings.Join(entries, ",") + `]}`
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
	project.run(0, "install", gitPkg.source+"@"+gitPkg.tag, "--lock-only")
	preview := project.run(0, "install", tesslFixturePin, "--dry-run", "--lock-only")
	if !strings.Contains(preview.output(), "Would pin the observed public Tessl snapshot") {
		t.Fatalf("missing human pin notice: %s", preview.output())
	}
	install := project.run(0, "install", tesslFixturePin, "--json", "--lock-only")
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
		command := "realize"
		if draft.file == dependency.ProjectFilename {
			command = "verify" // A writer can upgrade an older project schema.
		}
		if got := project.run(cli.ExitOperational, command); !strings.Contains(got.output(), draft.want) {
			t.Fatalf("under-stamped or inconsistent Tessl state not refused: %s", got.output())
		}
		project.assertUnchanged(before, "invalid Tessl state")
		reverify2Put(t, project.root, draft.file, valid, 0o644)
	}
	project.run(0, "install", tesslFixturePin, "--if-missing", "--lock-only")
	project.run(0, "update", tesslFixtureSource, "--lock-only")
	project.run(0, "outdated")
	project.run(0, "verify")
	if len(registry.calls) != calls {
		t.Fatalf("immutable operations unexpectedly contacted Tessl: %v", registry.calls[calls:])
	}
	project.assertUnchanged(settled, "offline Tessl operations")

	files := tesslJourneyFiles()
	slices.Reverse(files)
	registry.seed(t, files)
	project.run(0, "install", tesslFixturePin, "--lock-only")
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
	for _, source := range []string{tesslFixtureSource + "@^1.2.3", tesslFixtureSource + "@1.2"} {
		project.run(cli.ExitUsage, "install", source)
	}
	project.run(cli.ExitUsage, "install", tesslFixtureSource+"@latest", "--hold")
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

func TestCLITesslFreshnessReportsLockedArchiveDenial(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 2\nagents: [codex]\nfreshness: none\n", 0o644)
	project.run(0, "install", tesslFixturePin)
	project.run(0, "realize", "--track")
	settled := project.snapshot()

	registry.status = http.StatusForbidden
	calls := len(registry.calls)
	got := project.run(cli.ExitOperational, "freshness", "run", "--policy", "install").output()
	for _, want := range []string{tesslFixturePin, "HTTP 403", "check that this exact version is public", "acr check --project "} {
		if !strings.Contains(got, want) {
			t.Errorf("freshness replay diagnostic lacks %q: %s", want, got)
		}
	}
	if len(registry.calls) != calls+1 || registry.calls[calls] != "application/gzip "+tesslFixtureURL {
		t.Fatalf("freshness must replay the locked archive without listing versions: %v", registry.calls[calls:])
	}
	project.assertUnchanged(settled, "refused Tessl freshness replay")
}

func TestCLITesslLatestOrderedUpdatesJourney(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 2\nagents: [codex]\nfreshness: none\n", 0o644)
	const first, next, later = "2.10.0", "3.0.0+build-1", "3.1.0"
	const cursor = "next+= /"
	link := tesslVersionURL + "?" + url.Values{"page[after]": {cursor}}.Encode()
	registry.pages[""] = fmt.Sprintf(`{"links":{"next":%q},"data":[
		{"attributes":{"version":"9.0.0-rc.1","prerelease":null,"archived":false}},
		{"attributes":{"version":"8.0.0","prerelease":"flagged","archived":false}},
		{"attributes":{"version":"7.0.0","prerelease":null,"archived":true}}]}`, link)
	registry.pages[cursor] = strings.Replace(tesslStablePage(first+"+build.1", "2.9.0"), `"next":null`, `"next":"?page%5Bafter%5D=last"`, 1)
	registry.pages["last"] = tesslStablePage(first)
	registry.seedVersion(t, first)
	project.run(0, "install", tesslFixtureSource, "--lock-only")
	if row := npmJourneyLock(t, project, tesslFixtureSource); row.Requested != "latest" || row.PackageVersion != first || row.Kind != dependency.ResolutionVersion {
		t.Fatalf("install did not lock the highest stable version: %+v", row)
	}
	if len(registry.calls) != 4 || !strings.HasSuffix(registry.calls[3], "/"+first+"/files") {
		t.Fatalf("install should follow the cursor then fetch only the selected archive: %v", registry.calls)
	}
	project.run(0, "realize", "--track")
	settled := project.snapshot()
	registry.pages[""] = tesslStablePage(first, next)
	registry.seedVersion(t, next)
	calls := len(registry.calls)
	if got := project.run(0, "outdated").stdout; !strings.Contains(got, tesslFixtureSource+" "+first+" -> "+next) {
		t.Fatalf("outdated did not report the newer stable publication: %s", got)
	}
	if got := project.run(0, "freshness", "run", "--policy", "outdated").output(); !strings.Contains(got, "acr update "+tesslFixtureSource) {
		t.Fatalf("freshness did not recommend explicit update: %s", got)
	}
	project.run(0, "install", "--lock-only")
	project.run(0, "install", tesslFixtureSource, "--if-missing", "--lock-only")
	if len(registry.calls) != calls+2 || !strings.HasPrefix(registry.calls[calls], "application/json ") || !strings.HasPrefix(registry.calls[calls+1], "application/json ") {
		t.Fatalf("expected metadata only from outdated and no install requests: %v", registry.calls[calls:])
	}
	project.run(0, "freshness", "run", "--policy", "install")
	for _, call := range registry.calls[calls+2:] {
		if call != "application/gzip "+tesslVersionURL+"/"+first+"/files" {
			t.Fatalf("install freshness did not replay the original pin: %s", call)
		}
	}
	project.assertUnchanged(settled, "metadata-only and unattended operations")
	if got := project.run(0, "update", tesslFixtureSource, "--dry-run").output(); !strings.Contains(got, "Would pin the observed public Tessl snapshot") {
		t.Fatalf("update preview did not report the proposed snapshot: %s", got)
	}
	project.assertUnchanged(settled, "Tessl update preview")
	project.run(0, "update")
	if row := npmJourneyLock(t, project, tesslFixtureSource); row.PackageVersion != next {
		t.Fatalf("explicit update did not move the lock: %+v", row)
	}
	settled = project.snapshot()
	registry.pages[""] = tesslStablePage("3.0.0+build-2")
	if got := project.run(0, "outdated").stdout; !strings.Contains(got, "are current") {
		t.Fatalf("equal precedence counted as a newer version: %s", got)
	}
	project.run(0, "update", tesslFixtureSource)
	project.run(0, "install", tesslFixtureSource+"@latest")
	project.assertUnchanged(settled, "build-metadata-only version change")
	registry.pages[""] = tesslStablePage(first)
	for _, args := range [][]string{{"outdated"}, {"update", tesslFixtureSource}, {"install", tesslFixtureSource + "@latest"}} {
		if got := project.run(cli.ExitOperational, args...).output(); !strings.Contains(got, "older than locked") {
			t.Fatalf("%v did not refuse the regression: %s", args, got)
		}
		project.assertUnchanged(settled, "registry version regression")
	}
	registry.pages[""] = tesslStablePage(first, next, later)
	calls = len(registry.calls)
	if got := project.run(cli.ExitOperational, "update", tesslFixtureSource).output(); !strings.Contains(got, "not anonymously available") {
		t.Fatalf("missing selected archive did not fail: %s", got)
	}
	if len(registry.calls) != calls+2 || !strings.HasSuffix(registry.calls[calls+1], "/"+later+"/files") {
		t.Fatalf("update must not try any older archive: %v", registry.calls[calls:])
	}
	project.assertUnchanged(settled, "refused Tessl archive")
	registry.pages[""] = tesslStablePage(next)
	registry.byVersion[next] = ffaArchive(t, []ffaTarEntry{
		{name: ".tessl-plugin/plugin.json", kind: tar.TypeReg, body: fmt.Sprintf(`{"name":"acme/demo","version":%q,"rules":["rules/drift.md"]}`, next)},
		{name: "rules/drift.md", kind: tar.TypeReg, body: "Different rule at the same version.\n"},
	})
	if got := project.run(cli.ExitOperational, "update", tesslFixtureSource).output(); !strings.Contains(got, "same-version Tessl content drift") {
		t.Fatalf("latest update replaced a same-version digest: %s", got)
	}
	project.assertUnchanged(settled, "refused Tessl drift")

	const good = "2.10.0-rc.1+observed"
	registry.seedVersion(t, good)
	project.run(cli.ExitUsage, "install", tesslFixtureSource+"@"+good, "--json")
	registry.listingStatus = http.StatusServiceUnavailable
	calls = len(registry.calls)
	project.run(0, "install", tesslFixtureSource+"@"+good, "--hold", "--lock-only")
	if len(registry.calls) != calls+1 || registry.calls[calls] != "application/gzip "+tesslVersionURL+"/"+good+"/files" {
		t.Fatalf("explicit hold must fetch only the exact rollback archive when listing returns 503: %v", registry.calls[calls:])
	}
	if row := npmJourneyLock(t, project, tesslFixtureSource); row.Requested != "latest" || row.PackageVersion != good || row.Hold == nil || row.Hold.RejectedTag != next {
		t.Fatalf("rollback did not keep latest behind its barrier: %+v", row)
	}
	registry.listingStatus = 0
	settled = project.snapshot()
	registry.pages[""] = tesslStablePage("3.0.0+other-build", "4.0.0-rc.1")
	if got := project.run(0, "outdated").stdout; strings.Contains(got, "acr resume") {
		t.Fatalf("equal precedence or prerelease crossed the barrier: %s", got)
	}
	registry.pages[""] = tesslStablePage(later)
	project.run(0, "outdated")
	if got := project.run(0, "update", tesslFixtureSource, "--lock-only").output(); !strings.Contains(got, "acr resume "+tesslFixtureSource) {
		t.Fatalf("held update did not suggest resume: %s", got)
	}
	project.assertUnchanged(settled, "hold preserved despite newer stable release")
	project.run(cli.ExitOperational, "resume", tesslFixtureSource)
	project.assertUnchanged(settled, "resume with unavailable archive")
	registry.seedVersion(t, later)
	if got := project.run(0, "resume", tesslFixtureSource).output(); !strings.Contains(got, "Pinned the observed public Tessl snapshot") {
		t.Fatalf("resume did not report the accepted snapshot: %s", got)
	}
	if row := npmJourneyLock(t, project, tesslFixtureSource); row.Requested != "latest" || row.PackageVersion != later || row.Hold != nil {
		t.Fatalf("resume did not restore latest tracking: %+v", row)
	}
	project.run(0, "install", tesslFixturePin, "--pin")
	settled = project.snapshot()
	calls = len(registry.calls)
	project.run(0, "update", tesslFixtureSource, "--lock-only")
	project.run(0, "outdated")
	if row := npmJourneyLock(t, project, tesslFixtureSource); row.Requested != "1.2.3" || row.PackageVersion != row.Requested || row.Hold != nil || len(registry.calls) != calls {
		t.Fatalf("permanent pin was not preserved: %+v, later calls %v", row, registry.calls[calls:])
	}
	project.assertUnchanged(settled, "permanent Tessl pin")
}

func TestCLITesslLatestRefusesIncompleteVersionListings(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 12\nagents: [codex]\nfreshness: none\ndependencies:\n  - source: tessl:acme/demo\n    requested: latest\n", 0o644)
	before := project.snapshot()
	for _, args := range [][]string{{"install"}, {"install", tesslFixtureSource, "--if-missing"}} {
		if got := project.run(cli.ExitOperational, args...).output(); !strings.Contains(got, "has no content pin") {
			t.Fatalf("%v did not require explicit snapshot acceptance: %s", args, got)
		}
		project.assertUnchanged(before, "no initial pin from unattended flows")
	}
	if len(registry.calls) != 0 {
		t.Fatalf("unattended flows attempted Tessl requests: %v", registry.calls)
	}
	linkPage := func(link string) string {
		return strings.Replace(tesslStablePage("1.2.3"), `"next":null`, fmt.Sprintf(`"next":%q`, link), 1)
	}
	for _, tc := range []struct {
		name, page, want string
		requests         int
	}{
		{"no eligible versions", tesslStablePage("2.0.0-beta.1", "1.2"), "no stable version", 1},
		{"missing continuation marker", `{"links":{},"data":[]}`, "invalid pagination", 1},
		{"cross-origin next", linkPage("https://example.net/v1/plugins/acme/demo/versions?page%5Bafter%5D=cursor"), "invalid pagination", 1},
		{"different package", linkPage("/v1/plugins/acme/other/versions?page%5Bafter%5D=cursor"), "invalid pagination", 1},
		{"repeated cursor", linkPage("?page%5Bafter%5D=cycle"), "invalid pagination", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subproject := *project
			subproject.t = t
			registry.pages[""], registry.pages["cycle"] = tc.page, tc.page
			calls := len(registry.calls)
			if got := subproject.run(cli.ExitOperational, "update", tesslFixtureSource).output(); !strings.Contains(got, tc.want) {
				t.Fatalf("expected %q: %s", tc.want, got)
			}
			if len(registry.calls) != calls+tc.requests {
				t.Fatalf("unexpected requests after unusable listing: %v", registry.calls[calls:])
			}
			subproject.assertUnchanged(before, "invalid version listing")
		})
	}
	registry.pages[""] = tesslStablePage("1.2.3")
	project.run(0, "update", tesslFixtureSource)
	if row := npmJourneyLock(t, project, tesslFixtureSource); row.Requested != "latest" || row.PackageVersion != "1.2.3" {
		t.Fatalf("explicit update did not establish the first tracked lock: %+v", row)
	}
}

func TestCLITesslLatestFreshClone(t *testing.T) {
	const manifest = "schemaVersion: 12\nagents: [codex]\ndependencies:\n  - source: tessl:acme/demo\n    requested: latest\n"
	t.Run("session install without apply callback", func(t *testing.T) {
		registry := newTesslJourneyRegistry(t)
		registry.pages[""] = tesslStablePage("1.2.3")
		project := newJourneyProject(t, nil)
		reverify2Put(t, project.root, dependency.ProjectFilename, manifest+"freshness: none\n", 0o644)
		service := dependency.NewService(dependency.NewResolver(nil))
		if _, err := service.ReconcileForFreshness(t.Context(), project.root, nil); err != nil {
			t.Fatal(err)
		}
		state := loadJourneyState(t, project)
		if state.Project.Freshness != "none" || journeyLock(t, state, tesslFixtureSource).PackageVersion != "1.2.3" {
			t.Fatalf("expected a session pin with unchanged policy: %+v", state)
		}
	})
	for _, tc := range []struct {
		stored, want string
		args         []string
	}{
		{"", "install", []string{"install"}},
		{"install", "install", []string{"install"}},
		{"install", "install", []string{"freshness", "run"}},
		{"install", "install", []string{"update"}},
		{"outdated", "install", []string{"install", "--freshness", "install"}},
		{"outdated", "outdated", []string{"freshness", "run", "--policy", "install"}},
		{"none", "none", []string{"freshness", "run", "--policy", "install"}},
	} {
		t.Run(tc.stored+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			registry := newTesslJourneyRegistry(t)
			registry.pages[""] = tesslStablePage("1.2.3")
			project := newJourneyProject(t, nil)
			projectYAML := manifest
			if tc.stored != "" {
				projectYAML += "freshness: " + tc.stored + "\n"
			}
			reverify2Put(t, project.root, dependency.ProjectFilename, projectYAML, 0o644)
			if tc.stored != tc.want && tc.stored != "" {
				before := project.snapshot()
				project.run(2, tc.args...)
				project.assertUnchanged(before, "unconfirmed install policy")
				project.run(0, "init", "--agent", "codex", "--freshness", tc.want, "--non-interactive")
			}
			project.run(0, tc.args...)
			if got := loadJourneyState(t, project).Project.Freshness; got != tc.want {
				t.Fatalf("stored policy %q, want %q", got, tc.want)
			}
			row := npmJourneyLock(t, project, tesslFixtureSource)
			if row.Requested != "latest" || row.PackageVersion != "1.2.3" || row.ContentHash == "" {
				t.Fatalf("missing observed snapshot: %+v", row)
			}
			registry.pages[""] = tesslStablePage("2.0.0")
			project.run(0, "install")
			if got := npmJourneyLock(t, project, tesslFixtureSource); got.ContentHash != row.ContentHash || got.PackageVersion != row.PackageVersion {
				t.Fatalf("bare install replaced the local snapshot: %+v", got)
			}
		})
	}
	for _, policy := range []string{"freshness: outdated\n", "freshness: install\n"} {
		t.Run("reviewed "+strings.TrimSpace(policy), func(t *testing.T) {
			registry := newTesslJourneyRegistry(t)
			project := newJourneyProject(t, nil)
			reverify2Put(t, project.root, dependency.ProjectFilename, manifest+policy, 0o644)
			before := project.snapshot()
			args := []string{"install"}
			if policy == "freshness: install\n" {
				project.run(2, "install", "--freshness", "outdated")
				project.assertUnchanged(before, "unconfirmed policy on a reviewed dependency")
				project.run(0, "init", "--agent", "codex", "--freshness", "outdated", "--non-interactive")
				before = project.snapshot()
				args = append(args, "--freshness", "outdated")
			}
			if got := project.run(cli.ExitOperational, args...).output(); !strings.Contains(got, "has no content pin") || len(registry.calls) != 0 {
				t.Fatalf("expected a missing pin refusal before registry access: %s, %v", got, registry.calls)
			}
			project.assertUnchanged(before, "missing reviewed Tessl pin")
		})
	}
}

func TestCLITesslLatestMigration(t *testing.T) {
	for _, policy := range []string{"", "install", "outdated"} {
		t.Run(policy, func(t *testing.T) {
			registry := newTesslJourneyRegistry(t)
			registry.pages[""] = tesslStablePage("1.2.3")
			github := newInProcessJourneyGitHub(t)
			old := newJourneySmallPackage(t, "example/alpha", "1.2.3")
			newer := newJourneySmallPackage(t, old.fullName, "2.0.0")
			for _, pkg := range []*journeyPackage{old, newer} {
				github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
			}
			project := newJourneyProject(t, github)
			journeyTesslConsumer(t, project, old)
			projectYAML := "schemaVersion: 12\nagents: [codex]\ndependencies:\n  - source: tessl:acme/demo\n    requested: latest\n"
			if policy != "" {
				projectYAML += "freshness: " + policy + "\n"
			}
			reverify2Put(t, project.root, dependency.ProjectFilename, projectYAML, 0o644)
			args := []string{"migrate", "tessl", "--map", old.fullName + "=" + old.source, "--vendor-unmapped", "--non-interactive"}
			if policy == "outdated" {
				before := project.snapshot()
				if got := project.run(cli.ExitOperational, args...).output(); !strings.Contains(got, "has no content pin\nrestore the reviewed lock") || len(registry.calls) != 0 {
					t.Fatalf("expected reviewed pin refusal: %s, %v", got, registry.calls)
				}
				project.assertUnchanged(before, "missing reviewed Tessl pin during migration")
				args = append(args, "--freshness", "install")
			}
			project.run(0, args...)
			state := loadJourneyState(t, project)
			if mapped := journeyLock(t, state, old.source); mapped.Requested != "latest" || mapped.Tag != newer.tag {
				t.Fatalf("expected latest release for exact Tessl dependency, got %+v", mapped)
			}
			row := journeyLock(t, state, tesslFixtureSource)
			if state.Project.Freshness != "install" || row.Requested != "latest" || row.PackageVersion != "1.2.3" || row.ContentHash == "" {
				t.Fatalf("migration policy %q, snapshot %+v", state.Project.Freshness, row)
			}
		})
	}

	t.Run("unmapped package resolves native latest", func(t *testing.T) {
		registry := newTesslJourneyRegistry(t)
		registry.pages[""] = tesslStablePage("2.0.0", "1.2.3")
		registry.seedVersion(t, "2.0.0")
		project := newJourneyProject(t, nil)
		reverify2Put(t, project.root, "tessl.json", `{"dependencies":{"acme/demo":{"version":"1.2.3"}}}`, 0o644)
		for _, file := range tesslJourneyFiles() {
			reverify2Put(t, project.root, ".tessl/plugins/acme/demo/"+file.name, file.body, 0o644)
		}
		if err := os.MkdirAll(project.path(".codex/skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../.tessl/plugins/acme/demo/skills/advocate", project.path(".codex/skills/tessl__advocate")); err != nil {
			t.Fatal(err)
		}
		project.run(0, "migrate", "tessl", "--non-interactive")
		state := loadJourneyState(t, project)
		row := journeyLock(t, state, tesslFixtureSource)
		if state.Project.Freshness != "install" || state.Project.Dependencies[0].Requested != "latest" || row.PackageVersion != "2.0.0" || row.ContentHash == "" {
			t.Fatalf("unexpected migration: %+v", state)
		}
	})
}

func TestCLITesslUpdateRequiresExactPin(t *testing.T) {
	registry := newTesslJourneyRegistry(t)
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 12\nagents: [codex]\nfreshness: install\ndependencies:\n  - source: tessl:acme/demo\n    requested: 1.2.3\n", 0o644)
	before := project.snapshot()

	if got := project.run(cli.ExitOperational, "update", tesslFixtureSource).output(); !strings.Contains(got, tesslFixturePin+" has no content pin") || len(registry.calls) != 0 {
		t.Fatalf("expected exact pin refusal before registry access: %s, %v", got, registry.calls)
	}
	project.assertUnchanged(before, "missing exact Tessl pin on update")
}

func TestCLIUninstallMissingLockWithTesslSurvivor(t *testing.T) {
	newTesslJourneyRegistry(t)
	github := newInProcessJourneyGitHub(t)
	pkg := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project := journeyConsumer(t, github, pkg, "codex")
	project.run(0, "install", tesslFixturePin, "--non-interactive")
	if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	before := project.snapshot()
	stopped := project.run(cli.ExitConflict, "uninstall", pkg.source, "--lock-only")
	if !strings.Contains(stopped.output(), tesslFixturePin) || !strings.Contains(stopped.output(), "Nothing was written") {
		t.Fatal(stopped.output())
	}
	project.assertUnchanged(before, "unresolvable Tessl survivor")
}

func TestCLIUninstallWithMultipleMissingTesslPins(t *testing.T) {
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 13\nagents: [cursor]\ndependencies:\n  - source: github:example/alpha\n    requested: latest\n  - source: tessl:acme/demo\n    requested: 1.2.3\n  - source: tessl:acme/other\n    requested: 1.2.3\n", 0o644)
	before := project.snapshot()
	for _, args := range [][]string{{"uninstall", "github:example/alpha"}, {"uninstall", "github:example/alpha", "--lock-only"}} {
		out := project.run(cli.ExitConflict, args...)
		if !strings.Contains(out.output(), "Restore the reviewed .agents/registry.lock") || !strings.Contains(out.output(), "tessl:acme/demo@1.2.3") || !strings.Contains(out.output(), "tessl:acme/other@1.2.3") || strings.Count(out.output(), "\nacr uninstall ") != 1 || !strings.Contains(out.output(), "-- github:example/alpha") {
			t.Fatal(out.output())
		}
		project.assertUnchanged(before, strings.Join(args, " "))
	}
}

func newTwoTesslRegistry(t *testing.T) *tesslJourneyRegistry {
	t.Helper()
	registry := newTesslJourneyRegistry(t)
	files := tesslJourneyFiles()
	for i := range 2 {
		files[i].body = strings.ReplaceAll(files[i].body, "acme/demo", "acme/other")
	}
	registry.other = ffaArchive(t, files)
	return registry
}

func TestCLITesslMixedPins(t *testing.T) {
	registry := newTwoTesslRegistry(t)
	registry.pages[""] = tesslStablePage("1.2.3")
	t.Chdir(t.TempDir())
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 12\nagents: [codex]\nfreshness: install\ndependencies:\n  - source: tessl:acme/demo\n    requested: latest\n  - source: tessl:acme/other\n    requested: 1.2.3\n", 0o644)
	before := project.snapshot()
	for _, tc := range []struct {
		args    []string
		missing string
	}{
		{[]string{"install", "tessl:acme/other@1.2.3", "--if-missing"}, "tessl:acme/other@1.2.3"},
		{[]string{"update", "tessl:acme/other"}, "tessl:acme/demo@latest"},
	} {
		if got := project.run(cli.ExitOperational, tc.args...).output(); !strings.Contains(got, tc.missing+" has no content pin") || len(registry.calls) != 0 {
			t.Fatalf("acr %v: expected missing pin refusal before registry access: %s, %v", tc.args, got, registry.calls)
		}
		project.assertUnchanged(before, "missing Tessl pin")
	}
	project.run(0, "install", "tessl:acme/other@1.2.3", "--lock-only")
	state := loadJourneyState(t, project)
	if journeyLock(t, state, tesslFixtureSource).Requested != "latest" || journeyLock(t, state, "tessl:acme/other").Requested != "1.2.3" {
		t.Fatalf("unexpected mixed pins: %+v", state.Lock)
	}
}

func TestCLITesslInstallMissingExactPins(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Run("edited local sibling", func(t *testing.T) {
		newTesslJourneyRegistry(t)
		project := newJourneyProject(t, nil)
		reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 12\nagents: [codex]\nfreshness: none\ndependencies:\n  - source: tessl:acme/demo\n    requested: 1.2.3\n", 0644)
		source := t.TempDir()
		if err := dependency.ExtractPackageArchive(newJourneySmallPackage(t, "local/sibling", "1.0.0").archive, source); err != nil {
			t.Fatal(err)
		}
		project.run(0, "install", "file:"+source, "--lock-only")
		reverify2Put(t, source, "rules/sibling.md", "Edited rule.\n", 0644)
		report := project.run(0, "list").stdout
		_, install, ok := strings.Cut(strings.TrimSpace(report), "To repair, run ")
		install, _, _ = strings.Cut(install, "\n")
		if !ok || !strings.Contains(report, "local files changed") {
			t.Fatal(report)
		}
		for _, command := range []string{printedTesslInstall(t, report), install} {
			if output, exit := runPrintedRepair(t, project.composedClient(), command); exit != 0 {
				t.Fatal(output)
			}
		}
		if after := project.run(0, "list").stdout; strings.Contains(after, "To repair") || !strings.Contains(after, "tessl:acme/demo 1.2.3") {
			t.Fatal(after)
		}
	})
	for _, policy := range []string{"install", "none", "outdated"} {
		t.Run(policy, func(t *testing.T) {
			newTwoTesslRegistry(t)
			project := newJourneyProject(t, nil)
			reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 12\nagents: [codex]\nfreshness: "+policy+"\ndependencies:\n  - source: tessl:acme/demo\n    requested: 1.2.3\n  - source: tessl:acme/other\n    requested: 1.2.3\n", 0o644)
			if policy == "install" {
				out := project.run(cli.ExitOperational, "freshness", "run").output()
				command := printedTesslInstall(t, out)
				if output, exit := runPrintedRepair(t, project.composedClient(), command); exit != 0 {
					t.Fatal(output)
				}
				if got := len(loadJourneyState(t, project).Lock.Dependencies); got != 1 {
					t.Fatalf("accepted one package, locked %d", got)
				}
			} else {
				for accepted := 1; accepted <= 2; accepted++ {
					out := project.run(cli.ExitOperational, "install").output()
					command := printedTesslInstall(t, out)
					output, exit := runPrintedRepair(t, project.composedClient(), command)
					if exit != 0 {
						t.Fatal(output)
					}
					if accepted == 1 && !strings.Contains(output, cli.ProjectCommand(project.root, "acr", "install")) {
						t.Fatal(output)
					}
					if got := len(loadJourneyState(t, project).Lock.Dependencies); got != accepted {
						t.Fatalf("accepted %d packages, locked %d", accepted, got)
					}
				}
			}
			out := project.run(0, "install", "--json").stdout
			if policy == "install" && !strings.Contains(out, cli.CodeTesslSnapshotPin) {
				t.Fatalf("bare install pinned the remaining exact version without a notice: %s", out)
			}
			state := loadJourneyState(t, project)
			for _, source := range []string{tesslFixtureSource, "tessl:acme/other"} {
				if row := journeyLock(t, state, source); row.PackageVersion != "1.2.3" || row.ContentHash == "" {
					t.Fatalf("missing exact pin: %+v", row)
				}
			}
		})
	}
}
