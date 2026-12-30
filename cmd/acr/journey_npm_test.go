package main

import (
	"bytes"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
)

const (
	journeyNPMSource   = "npm:acme/demo"
	journeyNPMName     = "@acme/demo"
	journeyNPMHost     = "registry.npmjs.org"
	journeyNPMPackage  = "/@acme%2Fdemo"
	journeyNPMSkillDir = ".codex/skills/acr____npm__acme__demo__advocate"
)

type journeyNPMVersion struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Dist    struct {
		Tarball   string `json:"tarball"`
		Integrity string `json:"integrity"`
	} `json:"dist"`
}

type journeyNPMRegistry struct {
	name         string
	versions     map[string]journeyNPMVersion
	archives     map[string][]byte
	calls        []string
	redirect     string
	replayOutage string
}

// These journeys don't run in parallel. Route the production npm transport
// without adding an endpoint or credential setting to the executable.
func newJourneyNPMRegistry(t *testing.T) *journeyNPMRegistry {
	t.Helper()
	registry := &journeyNPMRegistry{
		name: journeyNPMName, versions: map[string]journeyNPMVersion{}, archives: map[string][]byte{},
	}
	original := http.DefaultTransport
	http.DefaultTransport = registry
	t.Cleanup(func() { http.DefaultTransport = original })
	return registry
}

func (registry *journeyNPMRegistry) RoundTrip(request *http.Request) (*http.Response, error) {
	key := request.URL.EscapedPath()
	registry.calls = append(registry.calls, key)
	if request.URL.Host != journeyNPMHost || request.URL.Scheme != "https" || request.Method != http.MethodGet || request.URL.RawQuery != "" || request.URL.User != nil ||
		request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
		return nil, fmt.Errorf("npm fixture received a request outside the anonymous public HTTPS contract")
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
	var body []byte
	var err error
	packagePath := "/" + url.PathEscape(registry.name)
	switch {
	case key == packagePath:
		body, err = json.Marshal(map[string]any{"name": registry.name, "versions": registry.versions, "dist-tags": map[string]string{"latest": "1.2.0"}})
	case strings.HasPrefix(key, packagePath+"/"):
		metadata, found := registry.versions[strings.TrimPrefix(key, packagePath+"/")]
		if !found {
			response.StatusCode = http.StatusNotFound
		} else {
			body, err = json.Marshal(metadata)
		}
	default:
		if registry.redirect != "" {
			response.StatusCode = http.StatusFound
			response.Header.Set("Location", registry.redirect)
		} else if key == registry.replayOutage && slices.Contains(registry.calls[:len(registry.calls)-1], key) {
			// The first download succeeds during resolution. Only replay sees the outage.
			response.StatusCode = http.StatusServiceUnavailable
		} else if body = registry.archives[key]; body == nil {
			return nil, fmt.Errorf("unexpected npm archive request %q", key)
		}
	}
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}

func (registry *journeyNPMRegistry) seed(version string, archive []byte) {
	tarballPath := "/" + registry.name + "/-/" + path.Base(registry.name) + "-" + version + ".tgz"
	metadata := journeyNPMVersion{Name: registry.name, Version: version}
	metadata.Dist.Tarball = "https://" + journeyNPMHost + tarballPath
	digest := sha512.Sum512(archive)
	metadata.Dist.Integrity = "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
	registry.versions[version], registry.archives[tarballPath] = metadata, archive
}

func (registry *journeyNPMRegistry) assertCalls(t *testing.T, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(registry.calls, want) {
		t.Fatalf("npm requests = %v, want %v", registry.calls, want)
	}
	registry.calls = nil
}

func journeyNPMFiles(name, version, support string) []journeyFile {
	return []journeyFile{
		{path: "package.json", body: fmt.Sprintf(`{"name":%q,"version":%q,"scripts":{"postinstall":"node setup.js"}}`, name, version)},
		{path: "setup.js", body: "// Ordinary application file, not a skill.\n"},
		{path: "skills/advocate/SKILL.md", body: "---\nname: advocate\ndescription: Review one complaint.\n---\nRead references/guide.md.\n"},
		{path: "skills/advocate/references/guide.md", body: support},
	}
}

func npmJourneyLock(t *testing.T, project *journeyProject, source string) dependency.LockedDependency {
	t.Helper()
	state, err := dependency.LoadState(project.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range state.Lock.Dependencies {
		if row.Source == source {
			return row
		}
	}
	t.Fatalf("%s missing from lock", source)
	return dependency.LockedDependency{}
}

func TestCLINPMFreshnessReplayTransaction(t *testing.T) {
	npm := newJourneyNPMRegistry(t)
	npm.seed("1.2.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "1.2.0", "old support\n")))
	project := newJourneyProject(t, nil)
	clock := newJourneyClock()
	project.useClock(clock)
	project.run(0, "install", journeyNPMSource, "--agent", "codex", "--freshness", "install", "--non-interactive", "--lock-only")
	project.run(0, "realize")
	const support = journeyNPMSkillDir + "/references/guide.md"
	assertProjectFile(t, project, support, "old support\n", 0o644)
	if row := npmJourneyLock(t, project, journeyNPMSource); row.PackageVersion != "1.2.0" {
		t.Fatalf("initial npm lock = %+v", row)
	}
	npm.assertCalls(t, journeyNPMPackage, "/@acme/demo/-/demo-1.2.0.tgz", journeyNPMPackage+"/1.2.0", "/@acme/demo/-/demo-1.2.0.tgz")
	before := project.snapshot()

	const tarball = "/@acme/demo/-/demo-2.0.0.tgz"
	npm.seed("2.0.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "2.0.0", "new support\n")))
	npm.replayOutage = tarball
	project.run(1, "freshness", "run", "--policy", "install", "--json")
	npm.assertCalls(t, journeyNPMPackage, tarball, journeyNPMPackage+"/2.0.0", tarball)
	project.assertUnchanged(before, "npm exact-version replay outage")

	npm.replayOutage = ""
	clock.Advance(freshness.Window)
	project.run(0, "freshness", "run", "--policy", "install", "--json")
	npm.assertCalls(t, journeyNPMPackage, tarball, journeyNPMPackage+"/2.0.0", tarball)
	if row := npmJourneyLock(t, project, journeyNPMSource); row.PackageVersion != "2.0.0" {
		t.Fatalf("npm lock after retry = %+v", row)
	}
	assertProjectFile(t, project, support, "new support\n", 0o644)
	if project.snapshot()[dependency.ProjectFilename] != before[dependency.ProjectFilename] {
		t.Fatal("retry changed the npm declaration")
	}
}

func TestCLINPMFreshnessOfflineRecovery(t *testing.T) {
	binary := journeyBuiltBinary(t)
	npm := newJourneyNPMRegistry(t)
	npm.seed("1.2.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "1.2.0", "fixture\n")))
	tools := t.TempDir()
	configured := filepath.Join(tools, "acr fixture")
	if err := os.Symlink(binary, configured); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/dirname", filepath.Join(tools, "dirname")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", configured)
	for _, tc := range []struct {
		name, policy, requested, retry, lookup string
		missingLock                            bool
	}{
		{"outdated latest", "outdated", "latest", "outdated --json", "look up stable versions", false},
		{"install latest", "install", "latest", "outdated --json", "look up stable versions", false},
		{"install exact", "install", "1.2.0", "check", "look up exact version", false},
		{"install unresolved exact", "install", "1.2.0", "install --dry-run", "look up exact version", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			dir, err := filepath.EvalSymlinks(project.root)
			if err != nil {
				t.Fatal(err)
			}
			project.root = filepath.Join(dir, "project with spaces")
			if err := os.Mkdir(project.root, 0o755); err != nil {
				t.Fatal(err)
			}
			project.run(0, "init", "--agent", "codex", "--freshness", tc.policy, "--non-interactive")
			project.run(0, "install", journeyNPMSource+"@"+tc.requested, "--non-interactive")
			project.run(0, "realize")
			hook := project.path(nativeHookExecutable(".codex", "jbaruch/agentic-context-registry", "freshness-session-start", "session-start.sh"))
			if tc.missingLock {
				state := loadJourneyState(t, project)
				state.Lock.Dependencies = nil
				if err := dependency.WriteState(project.root, state); err != nil {
					t.Fatal(err)
				}
			}
			before := project.snapshot()

			// Only the seeded setup uses the in-process registry. The shipped
			// binary and its realized hook encounter the same local outage.
			var calls atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect || r.Host != journeyNPMHost+":443" {
					t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
				}
				calls.Add(1)
				http.Error(w, "fixture timeout", http.StatusGatewayTimeout)
			}))
			t.Cleanup(proxy.Close)
			t.Setenv("HTTPS_PROXY", proxy.URL)
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			env := environmentWith("PATH", tools)
			args := []string{"freshness", "run", "--project", project.root, "--json"}
			if tc.requested != "latest" {
				stdout, stderr, status := runACR(t, binary, append(args, "--policy", "outdated"), env)
				result := journeyResult(t, stdout)
				if status != 0 || stderr != "" || calls.Load() != 0 || len(result["outdated"].([]any)) != 0 {
					t.Fatalf("outdated exact pin exit %d, requests %d, stdout %q, stderr %q", status, calls.Load(), stdout, stderr)
				}
				notices, _ := result["notices"].([]any)
				if tc.missingLock {
					if len(notices) != 1 {
						t.Fatalf("missing lock notices = %v", notices)
					}
					notice := notices[0].(map[string]any)
					message, _ := notice["message"].(string)
					if notice["code"] != "dependency_needs_attention" || !strings.Contains(message, journeyNPMSource) ||
						!strings.Contains(message, cli.ProjectCommand(project.root, "acr", "install")) {
						t.Fatalf("missing lock repair = %v", notice)
					}
				} else if len(notices) != 0 {
					t.Fatalf("locked exact pin notices = %v", notices)
				}
			}
			stdout, stderr, status := runACR(t, binary, args, env)
			message := strings.TrimSuffix(stderr, "\n")
			if status != 1 || calls.Load() != 1 || !strings.HasPrefix(message, "freshness_offline: Freshness could not reach the public npm registry.") {
				t.Fatalf("direct exit %d, requests %d, stderr %q", status, calls.Load(), stderr)
			}
			envelope := journeyEnvelope(t, stdout)
			notices := envelope["result"].(map[string]any)["notices"].([]any)
			if envelope["ok"] != false || len(notices) != 1 || notices[0].(map[string]any)["code"] != "freshness_offline" {
				t.Fatalf("direct failure envelope = %v", envelope)
			}

			// Give the hook its own first attempt, then keep its state intact
			// through both the immediate manual retry and the automatic retry.
			store := freshness.Store{BaseDirectory: t.TempDir()}
			t.Setenv("ACR_STATE_HOME", store.BaseDirectory)
			env = environmentWith("PATH", tools)
			hookArgs := []string{"-c", journeySessionScript(t, hook), hook, "--policy", tc.policy}
			stdout, stderr, status = runACR(t, "/bin/bash", hookArgs, env)
			want := "Session-start status — freshness:\n"
			if status == 0 && stdout == "" && stderr == "" && calls.Load() == 2 {
				stdout, stderr, status = runACR(t, "/bin/bash", hookArgs, env)
				want += "From an earlier session's check. The project may have changed since:\n"
			}
			var payload struct {
				HookSpecificOutput struct{ HookEventName, AdditionalContext string }
			}
			if status != 0 || stderr != "" || json.Unmarshal([]byte(stdout), &payload) != nil || calls.Load() != 2 ||
				payload.HookSpecificOutput.HookEventName != "SessionStart" || payload.HookSpecificOutput.AdditionalContext != want+message {
				t.Fatalf("hook exit %d, requests %d, stdout %q, stderr %q", status, calls.Load(), stdout, stderr)
			}
			record, usable, err := store.Read(project.root)
			if err != nil || !usable || record.LastPolicy != freshness.Policy(tc.policy) || record.LastOutcome != freshness.OutcomeOffline {
				t.Fatalf("offline state = %+v, usable %t, error %v", record, usable, err)
			}
			_, advice, _ := strings.Cut(payload.HookSpecificOutput.AdditionalContext, "with `")
			retry := strings.TrimSuffix(advice, "`.")
			if !strings.Contains(retry, " "+tc.retry+" --project ") {
				t.Fatalf("unexpected recovery command %q", retry)
			}
			_, stderr, status = runACR(t, "/bin/sh", []string{"-c", retry}, env)
			if status != 1 || calls.Load() != 3 || !strings.Contains(stderr, tc.lookup) {
				t.Fatalf("manual retry exit %d, requests %d, stderr %q", status, calls.Load(), stderr)
			}
			stdout, _, status = runACR(t, binary, args, env)
			retryEnvelope := journeyEnvelope(t, stdout)
			retryResult, ok := retryEnvelope["result"].(map[string]any)
			if status != 1 || calls.Load() != 3 || retryEnvelope["ok"] != false || !ok || retryResult["throttled"] != true || retryResult["lastOutcome"] != "offline" {
				t.Fatalf("automatic retry exit %d, requests %d, stdout %q", status, calls.Load(), stdout)
			}
			if after, usable, err := store.Read(project.root); err != nil || !usable || after != record {
				t.Fatalf("retry changed the offline record to %+v, usable %t, error %v", after, usable, err)
			}
			project.assertUnchanged(before, "offline freshness and immediate retry")
		})
	}
}

func TestTimedOutSessionRecordsAttempt(t *testing.T) {
	project := newJourneyProject(t, nil)
	npm := newJourneyNPMRegistry(t)
	npm.seed("1.2.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "1.2.0", "fixture\n")))
	project.run(0, "install", journeyNPMSource, "--agent", "codex", "--freshness", "outdated", "--non-interactive")
	binary := journeyBuiltBinary(t)
	t.Setenv("ACR_BIN", binary)

	ready, request, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	defer request.Close()
	var calls atomic.Int32
	release := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			if _, err := request.WriteString("ready"); err != nil {
				t.Error(err)
			}
			<-release
		}
		http.Error(w, "offline fixture", http.StatusServiceUnavailable)
	}))
	defer proxy.Close()
	defer close(release)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// Expire the deadline when the real CLI is waiting on the registry.
	// An early CLI exit also wakes the supervisor so it can report the error.
	hook := project.path(nativeHookExecutable(".codex", "jbaruch/agentic-context-registry", "freshness-session-start", "session-start.sh"))
	source := journeySessionScript(t, hook)
	source = strings.Replace(source, "CHECK_TIMEOUT = 60", "CHECK_TIMEOUT = 0", 1)
	// Keep only the test's registry signal across detachment.
	source = strings.Replace(source, "os.closerange(3, done)", "os.close(3); os.closerange(6, done)", 1)
	source = strings.Replace(source, "start_new_session=True)", "start_new_session=True)\n        select.select([5, check.stdout], [], [])", 1)
	command := exec.Command("/bin/bash", "-c", source, hook, "--policy", "outdated")
	command.ExtraFiles = []*os.File{nil, nil, ready} // The hook uses 3 and 4.
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("session hook: %s, %v", out, err)
	}
	repeat := project.runBinary(binary, 1, "freshness", "run", "--policy", "outdated", "--json")
	result, ok := journeyEnvelope(t, repeat.stdout)["result"].(map[string]any)
	if calls.Load() != 1 || !ok || result["throttled"] != true {
		t.Fatalf("after timeout: %d registry requests, %s", calls.Load(), repeat.output())
	}
}

func TestCLINPMMixedSourceJourney(t *testing.T) {
	npm := newJourneyNPMRegistry(t)
	for _, version := range []string{"1.2.0", "1.10.0", "2.0.0-beta.1"} {
		npm.seed(version, journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, version, version+"\n")))
	}
	github := newInProcessJourneyGitHub(t)
	gitPkg := newJourneyPackage(t, "npm/acme", "1.0.0")
	selectedFiles := slices.Clone(gitPkg.files)
	for i := range selectedFiles {
		selectedFiles[i].path = "plugins/demo/" + selectedFiles[i].path
	}
	gitPkg.archive = journeyGitHubArchive(t, gitPkg.root, gitPkg.commit, selectedFiles)
	gitPkg.source += "#demo"
	github.SeedRelease(gitPkg.fullName, gitPkg.tag, gitPkg.commit, gitPkg.archive)
	project := newJourneyProject(t, github)
	project.useClock(newJourneyClock())
	checkReceiptVersion := func(wantLedger int) {
		t.Helper()
		// Only these platforms record checkout-bound target evidence.
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return
		}
		var receipt struct {
			Ledger struct {
				Version int `json:"schemaVersion"`
			} `json:"ledger"`
		}
		if err := json.Unmarshal([]byte(readProjectFile(t, project, ".agents/.acr-applied.json")), &receipt); err != nil {
			t.Fatal(err)
		}
		if receipt.Ledger.Version != wantLedger {
			t.Fatalf("receipt ledger version = %d, want %d", receipt.Ledger.Version, wantLedger)
		}
	}
	reverify2Put(t, project.root, "agents.yaml", "schemaVersion: 4\nagents: [claude-code, codex]\nfreshness: outdated\nsharedSkills: true\n", 0o644)
	project.run(0, "install", gitPkg.source)
	project.run(0, "realize")
	gitLock := npmJourneyLock(t, project, gitPkg.source)
	gitSkill := ".claude/skills/acr___npm__acme__demo__advocate/references/guide.md"
	gitSharedSkill := strings.Replace(gitSkill, ".claude/", ".agents/", 1)
	// Beside the shared tree Codex loads .agents/skills, so Claude Code holds the native copy.
	npmSkillDir := strings.Replace(journeyNPMSkillDir, ".codex/", ".claude/", 1)
	npmSharedSkill := strings.Replace(journeyNPMSkillDir, ".codex/", ".agents/", 1)
	gitInstructions := readProjectFile(t, project, "AGENTS.md")
	if !strings.Contains(gitInstructions, " source=github:npm/acme#demo ") {
		t.Fatal("GitHub marker did not use its existing source")
	}

	project.run(0, "install", journeyNPMSource+"@1.2.0", "--lock-only")
	npm.assertCalls(t, journeyNPMPackage+"/1.2.0", "/@acme/demo/-/demo-1.2.0.tgz")
	if row := npmJourneyLock(t, project, journeyNPMSource); row.Requested != "1.2.0" || row.PackageVersion != "1.2.0" {
		t.Fatalf("exact install = %+v", row)
	}
	project.run(0, "install", journeyNPMSource, "--lock-only")
	npm.assertCalls(t, journeyNPMPackage, "/@acme/demo/-/demo-1.10.0.tgz")
	row := npmJourneyLock(t, project, journeyNPMSource)
	// Fixed vector for this tarball and the single advocate skill descriptor.
	const wantDigest = "sha256:35bb7a0f82f8e44809e1494bff7dfc7b3e8511b91610c2b146406fae028ecc98"
	if row.Kind != dependency.ResolutionVersion || row.PackageVersion != "1.10.0" || row.Commit != "" || row.Tag != "" || row.ReleaseID != 0 || row.ContentHash != wantDigest {
		t.Fatalf("npm version lock = %+v", row)
	}
	list := project.run(0, "list").stdout
	if !strings.Contains(list, journeyNPMSource+" 1.10.0 (tracks latest)") || !strings.Contains(list, gitPkg.source+" "+gitPkg.tag+" (tracks latest)") {
		t.Fatalf("mixed list = %s", list)
	}

	npm.seed("2.0.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "2.0.0", "2.0.0\n")))
	project.run(0, "realize")
	npm.assertCalls(t, journeyNPMPackage+"/1.10.0", "/@acme/demo/-/demo-1.10.0.tgz")
	assertProjectFile(t, project, npmSkillDir+"/references/guide.md", "1.10.0\n", 0o644)
	assertProjectFile(t, project, gitSharedSkill, gitPkg.body(t, "skills/advocate/references/guide.md"), 0o644)
	assertProjectFile(t, project, gitSkill, gitPkg.body(t, "skills/advocate/references/guide.md"), 0o644)
	assertProjectFile(t, project, npmSharedSkill+"/references/guide.md", "1.10.0\n", 0o644)
	checkReceiptVersion(4)
	for _, draft := range []struct {
		file, from, to, diagnostic string
	}{
		{dependency.ProjectFilename, "schemaVersion: 10", "schemaVersion: 9", "set schemaVersion 10"},
		{dependency.LockFilename, "schemaVersion: 8", "schemaVersion: 7", "set schemaVersion 8"},
		{dependency.LockFilename, "schemaVersion: 4", "schemaVersion: 3", "set schemaVersion 4 in the realization ledger"},
	} {
		valid := readProjectFile(t, project, draft.file)
		reverify2Put(t, project.root, draft.file, strings.Replace(valid, draft.from, draft.to, 1), 0o644)
		before := project.snapshot()
		command := "realize"
		if draft.file == dependency.ProjectFilename {
			command = "verify" // A writer can upgrade an older project schema.
		}
		if refusal := project.run(cli.ExitOperational, command); !strings.Contains(refusal.stderr, draft.diagnostic) {
			t.Fatalf("realize with draft %s: %s", draft.file, refusal.stderr)
		}
		project.assertUnchanged(before, "refused draft npm state")
		reverify2Put(t, project.root, draft.file, valid, 0o644)
	}
	npm.assertCalls(t)
	if body := readProjectFile(t, project, "AGENTS.md"); body != gitInstructions {
		t.Fatalf("npm changed GitHub-managed instructions:\n%s", body)
	}
	if lock := readProjectFile(t, project, dependency.LockFilename); strings.Contains(lock, journeyNPMHost) || strings.Contains(lock, "integrity:") {
		t.Fatal("lock retained a transport URL or a second checksum")
	}
	for name := range project.snapshot() {
		if strings.Contains(name, "setup.js") || strings.HasSuffix(name, "package.json") {
			t.Fatalf("unexpected realized npm application file: %s", name)
		}
	}
	settled := project.snapshot()
	outdated := project.run(0, "outdated")
	if !strings.Contains(outdated.stdout, journeyNPMSource+" 1.10.0 -> 2.0.0") {
		t.Fatalf("outdated = %s", outdated.stdout)
	}
	fresh := project.run(0, "freshness", "run", "--policy", "outdated", "--json")
	if !strings.Contains(fresh.output(), "1.10.0 -> 2.0.0") || strings.Contains(fresh.output(), "1.10.0 ()") {
		t.Fatalf("freshness notice = %s", fresh.output())
	}
	npm.assertCalls(t, journeyNPMPackage, journeyNPMPackage)
	project.assertUnchanged(settled, "metadata-only outdated and freshness")

	project.run(0, "freshness", "run", "--policy", "install", "--json")
	npm.assertCalls(t, journeyNPMPackage, "/@acme/demo/-/demo-2.0.0.tgz", journeyNPMPackage+"/2.0.0", "/@acme/demo/-/demo-2.0.0.tgz")
	assertProjectFile(t, project, npmSkillDir+"/references/guide.md", "2.0.0\n", 0o644)
	project.run(0, "install", journeyNPMSource+"@1.10.0", "--hold", "--non-interactive", "--lock-only")
	npm.assertCalls(t, journeyNPMPackage, journeyNPMPackage+"/1.10.0", "/@acme/demo/-/demo-1.10.0.tgz")
	row = npmJourneyLock(t, project, journeyNPMSource)
	if row.PackageVersion != "1.10.0" || row.Hold == nil || row.Hold.RejectedTag != "2.0.0" || row.Hold.RejectedCommit != "" || row.Hold.RejectedReleaseID != 0 {
		t.Fatalf("held npm lock = %+v", row)
	}
	if output := project.run(0, "outdated").stdout; strings.Contains(output, "acr resume") {
		t.Fatalf("equal barrier produced a resume suggestion: %s", output)
	}
	npm.seed("3.0.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "3.0.0", "3.0.0\n")))
	outdatedJSON := journeyResult(t, project.run(0, "outdated", "--json").stdout)
	rows := outdatedJSON["outdated"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["resumeCommand"] != cli.ProjectCommand(project.root, "acr", "resume", journeyNPMSource) {
		t.Fatalf("npm resume command in selected project: %v", rows)
	}
	if output := project.run(0, "update", journeyNPMSource, "--lock-only").output(); !strings.Contains(output, "acr resume "+journeyNPMSource) {
		t.Fatalf("newer candidate did not produce a resume suggestion: %s", output)
	}
	npm.assertCalls(t, journeyNPMPackage, journeyNPMPackage, journeyNPMPackage)
	if held := npmJourneyLock(t, project, journeyNPMSource); !reflect.DeepEqual(row, held) {
		t.Fatalf("update moved held lock to %+v", held)
	}
	project.run(0, "resume", journeyNPMSource)
	assertProjectFile(t, project, npmSkillDir+"/references/guide.md", "3.0.0\n", 0o644)
	project.run(0, "uninstall", journeyNPMSource)
	checkReceiptVersion(3)
	project.run(0, "check")
	npm.assertCalls(t, journeyNPMPackage, "/@acme/demo/-/demo-3.0.0.tgz", journeyNPMPackage+"/3.0.0", "/@acme/demo/-/demo-3.0.0.tgz")
	if got := npmJourneyLock(t, project, gitPkg.source); !reflect.DeepEqual(got, gitLock) {
		t.Fatalf("GitHub lock changed from %+v to %+v", gitLock, got)
	}
	assertProjectFile(t, project, gitSharedSkill, gitPkg.body(t, "skills/advocate/references/guide.md"), 0o644)
	assertProjectFile(t, project, gitSkill, gitPkg.body(t, "skills/advocate/references/guide.md"), 0o644)
	files := project.snapshot()
	for _, name := range []string{npmSkillDir + "/SKILL.md", npmSkillDir + "/references/guide.md", npmSharedSkill + "/SKILL.md", npmSharedSkill + "/references/guide.md"} {
		if _, found := files[name]; found {
			t.Fatalf("uninstall did not remove %s", name)
		}
	}
}

func TestCLINPMLongNativeNameJourney(t *testing.T) {
	npm := newJourneyNPMRegistry(t)
	scope, pkg := strings.Repeat("s", 100), strings.Repeat("p", 111)
	npm.name = "@" + scope + "/" + pkg
	source := "npm:" + scope + "/" + pkg
	skill := strings.Repeat("writing-", 6) + "effective-notes"
	skillRoot := "skills/" + skill
	seed := func(version, guide string) {
		t.Helper()
		npm.seed(version, journeyPlainArchive(t, "package", []journeyFile{
			{path: "package.json", body: fmt.Sprintf(`{"name":%q,"version":%q}`, npm.name, version)},
			{path: skillRoot + "/SKILL.md", body: "---\nname: " + skill + "\ndescription: Write meeting notes.\n---\nRead references/guide.md.\n"},
			{path: skillRoot + "/references/guide.md", body: guide},
		}))
	}
	const lockedVersion = "1.2.0"
	seed(lockedVersion, "Summarize the decisions.\n")
	packagePath := "/@" + scope + "%2F" + pkg
	exactPath := packagePath + "/" + lockedVersion
	archivePath := "/" + npm.name + "/-/" + pkg + "-" + lockedVersion + ".tgz"

	project := newJourneyProject(t, nil)
	empty := project.snapshot()
	missing := project.run(1, "install", source+"@1.0.0", "--agent", "codex", "--freshness", "none", "--non-interactive")
	if !strings.Contains(missing.stderr, "not found") {
		t.Fatalf("missing first install: %s", missing.stderr)
	}
	npm.assertCalls(t, packagePath+"/1.0.0")
	project.assertUnchanged(empty, "failed first install")
	project.run(0, "install", source, "--agent", "codex", "--freshness", "none", "--non-interactive", "--lock-only")
	npm.assertCalls(t, packagePath, archivePath)
	locked := npmJourneyLock(t, project, source)
	if locked.PackageVersion != lockedVersion || locked.Requested != "latest" {
		t.Fatalf("npm version lock = %+v", locked)
	}

	seed("2.0.0", "Summarize the action items.\n")
	project.run(0, "realize")
	npm.assertCalls(t, exactPath, archivePath)
	const skillsRoot = ".codex/skills"
	dirs, err := os.ReadDir(project.path(skillsRoot))
	if err != nil || len(dirs) != 1 || !dirs[0].IsDir() {
		t.Fatalf("expected one realized npm skill directory, got %v: %v", dirs, err)
	}
	name := dirs[0].Name()
	if len(name) > 255 {
		t.Fatalf("native npm skill name has %d bytes", len(name))
	}
	assertProjectFile(t, project, skillsRoot+"/"+name+"/references/guide.md", "Summarize the decisions.\n", 0o644)
	if got := npmJourneyLock(t, project, source); !reflect.DeepEqual(got, locked) {
		t.Fatalf("realize changed the npm lock from %+v to %+v", locked, got)
	}
	settled := project.snapshot()
	project.run(0, "realize")
	npm.assertCalls(t, exactPath, archivePath)
	project.run(0, "check")
	npm.assertCalls(t, exactPath, archivePath)
	project.assertUnchanged(settled, "repeated realization of the long npm skill")

	seed(lockedVersion, "Replacement notes.\n")
	if result := project.run(1, "realize"); !strings.Contains(result.stderr, "content hash mismatch") {
		t.Fatalf("expected changed bytes to fail exact replay, got %s", result.stderr)
	}
	npm.assertCalls(t, exactPath, archivePath)
	project.assertUnchanged(settled, "refused exact replay of changed bytes for the long npm skill")

	project.run(0, "uninstall", source)
	project.run(0, "check")
	npm.assertCalls(t)
	files := project.snapshot()
	for _, file := range []string{"SKILL.md", "references/guide.md"} {
		if _, found := files[skillsRoot+"/"+name+"/"+file]; found {
			t.Fatalf("uninstall retained the long npm skill file %s", file)
		}
	}
	for _, file := range []string{"agents.yaml", dependency.LockFilename} {
		if strings.Contains(readProjectFile(t, project, file), source) {
			t.Fatalf("uninstall retained %s in %s", source, file)
		}
	}
}

func TestCLINPMPortablePackageLayout(t *testing.T) {
	for _, order := range []string{"parent first", "child first"} {
		t.Run(order, func(t *testing.T) {
			npm := newJourneyNPMRegistry(t)
			project := newJourneyProject(t, nil)
			project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")

			// The guide file already implies a references directory.
			seed := func(version, parent string) {
				files := journeyNPMFiles(journeyNPMName, version, "ordinary guide\n")
				files = append(files, journeyFile{path: parent})
				if order == "parent first" {
					slices.Reverse(files)
				}
				npm.seed(version, journeyPlainArchive(t, "package", files))
			}
			seed("1.0.0", "skills/advocate/references/")
			project.run(0, "install", journeyNPMSource)
			project.run(0, "realize")
			assertProjectFile(t, project, journeyNPMSkillDir+"/references/guide.md", "ordinary guide\n", 0o644)
			settled := project.snapshot()

			for _, parent := range []string{"skills/advocate/References/", "skills/advocate/references"} {
				seed("1.1.0", parent)
				result := project.run(1, "update", journeyNPMSource)
				if !strings.Contains(result.stderr, "under canonical normalization and Unicode full case folding") {
					t.Fatalf("update with parent %q: %s", parent, result.stderr)
				}
				project.assertUnchanged(settled, "refused update with parent "+parent)
			}
		})
	}
}

func TestCLINPMVerificationFailuresPreserveProject(t *testing.T) {
	npm := newJourneyNPMRegistry(t)
	project := newJourneyProject(t, nil)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	empty := project.snapshot()
	for _, source := range []string{"unsupported:acme/demo", "skills-sh:acme/demo", "npm:acme__tools/demo", journeyNPMSource + "@^1.0", journeyNPMSource + "@v1.0.0", journeyNPMSource + "@1.0.0-beta.1"} {
		project.run(2, "install", source)
	}
	npm.assertCalls(t)
	project.assertUnchanged(empty, "unsupported sources and requests")
	version := "1.2.0"
	archive := journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, version, "original\n"))
	tarball := "/@acme/demo/-/demo-1.2.0.tgz"
	exact := journeyNPMPackage + "/1.2.0"
	spec := journeyNPMSource + "@" + version
	fail := func(want string, args ...string) {
		t.Helper()
		if result := project.run(1, args...); !strings.Contains(result.stderr, want) {
			t.Fatalf("%v failure = %s, want %q", args, result.stderr, want)
		}
	}
	npm.seed(version, archive)
	original := npm.versions[version]
	for _, mismatch := range []journeyNPMVersion{
		{Name: "@acme/other", Version: version, Dist: original.Dist},
		{Name: journeyNPMName, Version: "1.2.1", Dist: original.Dist},
	} {
		npm.versions[version] = mismatch
		fail("version metadata does not match", "install", spec)
		npm.assertCalls(t, exact)
	}
	for _, integrity := range []string{"", "sha1-Zml4dHVyZQ=="} {
		changed := original
		changed.Dist.Integrity = integrity
		npm.versions[version] = changed
		fail("must advertise a SHA-512", "install", spec)
		npm.assertCalls(t, exact)
	}
	changed := original
	changed.Dist.Tarball = "https://example.invalid/demo.tgz"
	npm.versions[version] = changed
	fail("must use the public HTTPS registry origin", "install", spec)
	npm.assertCalls(t, exact)
	npm.versions[version] = original
	npm.redirect = "https://example.invalid/demo.tgz"
	fail("redirects are not supported", "install", spec)
	npm.assertCalls(t, exact, tarball)
	npm.redirect = ""

	files := journeyNPMFiles("@acme/other", version, "ordinary support\n")
	npm.seed(version, journeyPlainArchive(t, "package", files))
	fail("package.json name and version must match", "install", spec)
	npm.assertCalls(t, exact, tarball)
	files = journeyNPMFiles(journeyNPMName, version, "ordinary support\n")
	npm.seed(version, journeyPlainArchive(t, "package", files[:2]))
	fail("must contain skills/<id>/SKILL.md", "install", spec)
	npm.assertCalls(t, exact, tarball)
	npm.seed(version, journeyPlainArchive(t, "package", append(files, journeyFile{path: "agent-plugin.yaml", body: "schemaVersion: 1\n"})))
	fail("authored agent-plugin.yaml is not supported", "install", spec)
	npm.assertCalls(t, exact, tarball)
	project.assertUnchanged(empty, "refused npm installs")

	npm.seed(version, archive)
	project.run(0, "install", journeyNPMSource, "--lock-only")
	project.run(0, "realize")
	npm.assertCalls(t, journeyNPMPackage, tarball, exact, tarball)
	settled := project.snapshot()
	replacement := journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, version, "replacement\n"))
	npm.archives[tarball] = replacement
	fail("tarball integrity mismatch", "realize")
	npm.assertCalls(t, exact, tarball)
	npm.seed(version, replacement)
	fail("content hash mismatch", "realize")
	fail("content hash mismatch", "update", journeyNPMSource)
	npm.assertCalls(t, exact, tarball, journeyNPMPackage, tarball)
	repacked := journeyNPMFiles(journeyNPMName, version, "original\n")
	slices.Reverse(repacked)
	npm.seed(version, journeyPlainArchive(t, "package", repacked))
	fail("content hash mismatch", "realize")
	npm.assertCalls(t, exact, tarball)
	project.assertUnchanged(settled, "replacement archive failures")

	npm.seed("2.0.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "2.0.0", "another version\n")[:2]))
	fail("must contain skills/<id>/SKILL.md", "update", journeyNPMSource)
	npm.assertCalls(t, journeyNPMPackage, "/@acme/demo/-/demo-2.0.0.tgz")
	delete(npm.versions, "2.0.0")
	delete(npm.versions, version)
	npm.seed("1.0.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "1.0.0", "older version\n")))
	fail("older than locked", "update", journeyNPMSource)
	fail("not found", "realize")
	npm.assertCalls(t, journeyNPMPackage, exact)
	project.assertUnchanged(settled, "invalid newer or unpublished npm versions")
}
