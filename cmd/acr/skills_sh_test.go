package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/dependencytest"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const skillSource = "skills-sh:acme/demo#advocate"

// This double implements only the join above archive intake. Each invocation
// returns an inert tree, an adapted manifest and a digest for that selection.
type skillFixture struct {
	dependency.Remote
	t         *testing.T
	tip       string
	lookups   int
	lookupErr error
	reads     []string
	onRead    func(string, string) error
	changed   bool
}

func (f *skillFixture) PublicDefaultCommit(_ context.Context, repo dependency.Repository) (string, error) {
	if repo.FullName() != "acme/demo" {
		return "", fmt.Errorf("unexpected repository %s", repo.FullName())
	}
	f.lookups++
	return f.tip, f.lookupErr
}

func (f *skillFixture) MaterializePublicSkill(_ context.Context, locked dependency.LockedDependency) (dependency.MaterializedPackage, string, func() error, error) {
	f.t.Helper()
	repo, slug, selected := strings.Cut(locked.Source, "#")
	if repo != "skills-sh:acme/demo" || !selected || locked.Kind != dependency.ResolutionCommit {
		f.t.Fatalf("unexpected selection %#v", locked)
	}
	commit := locked.Commit
	f.reads = append(f.reads, slug+"@"+commit)
	if f.onRead != nil {
		if err := f.onRead(slug, commit); err != nil {
			return dependency.MaterializedPackage{}, "", nil, err
		}
	}
	root := f.t.TempDir()
	path := "plugins/" + commit[:1] + "/skills/" + slug
	dir := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(dir, 0755); err != nil {
		f.t.Fatal(err)
	}
	body := "---\nname: " + slug + "\ndescription: Selected skill fixture\n---\n" + commit + "\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "support"), []byte(commit), 0755); err != nil {
		f.t.Fatal(err)
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%t", path, body, f.changed))))
	pkg := dependency.MaterializedPackage{Root: root, Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{Skills: []manifest.SkillArtifact{{ID: slug, Path: path}}}}}
	return pkg, digest, func() error { return os.RemoveAll(root) }, nil
}

func TestSkillsSHPublicArchiveCLI(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	const (
		api    = "https://api.github.com/repos/acme/demo"
		doc    = "---\nname: advocate\ndescription: A fixture skill\n---\nSelected skill.\n"
		script = "example only\n"
		digest = "sha256:83bb1ce6feaed9e4551f14d398d23bab93ef157dc0aeb320b387c779515ff712"
		native = ".codex/skills/acr____skills-sh__acme__demo__advocate__advocate"
	)
	commit := strings.Repeat("a", 40)
	candidate := strings.Repeat("b", 40)
	tip := commit
	sibling := journeyFile{path: "skills/other/SKILL.md", body: "---\nname: other\ndescription: Another skill\n---\n"}
	files := []journeyFile{
		{path: "plugins/tools/advocate/SKILL.md", body: doc},
		{path: "plugins/tools/advocate/scripts/example", body: script, executable: true},
		sibling,
	}
	archive := journeyPlainArchive(t, "repo", files)
	candidateArchive := journeyPlainArchive(t, "repo", []journeyFile{sibling})
	var requests []string
	offline := false
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: selectedInstallTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatalf("expected anonymous GET for %s", req.URL)
		}
		requests = append(requests, req.URL.String())
		if offline {
			return nil, errors.New("fixture connection unavailable")
		}
		var body io.Reader
		switch req.URL.String() {
		case api:
			body = strings.NewReader(`{"private":false,"default_branch":"main"}`)
		case api + "/git/ref/heads/main":
			body = strings.NewReader(fmt.Sprintf(`{"ref":"refs/heads/main","object":{"type":"commit","sha":%q}}`, tip))
		case api + "/tarball/" + commit:
			body = bytes.NewReader(archive)
		case api + "/tarball/" + candidate:
			body = bytes.NewReader(candidateArchive)
		default:
			t.Fatalf("unexpected public request %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
	})}))
	run := func(exit int, args ...string) string { t.Helper(); return ffaRun(t, client, root, exit, args...) }
	run(0, "install", skillSource, "--agent", "codex", "--freshness", "none", "--non-interactive", "--lock-only")
	archiveURL := api + "/tarball/" + commit
	if !slices.Equal(requests, []string{api, api + "/git/ref/heads/main", archiveURL}) {
		t.Fatalf("install requests = %v", requests)
	}
	requests = nil
	run(0, "realize", "--track")
	state, err := dependency.LoadState(root)
	if err != nil || len(state.Lock.Dependencies) != 1 {
		t.Fatalf("load installed lock = %+v, %v", state.Lock.Dependencies, err)
	}
	lock := state.Lock.Dependencies[0]
	if lock.Source != skillSource || lock.Requested != "latest" || lock.Kind != dependency.ResolutionCommit || lock.Commit != commit || lock.ContentHash != digest {
		t.Fatalf("installed lock = %+v", lock)
	}
	ffaAssertFile(t, root, native+"/SKILL.md", doc, 0644)
	ffaAssertFile(t, root, native+"/scripts/example", script, 0755)
	before := snapshotProjectTree(t, root)
	requests = nil
	offline = true
	run(0, "verify")
	if len(requests) != 0 {
		t.Fatalf("offline verify issued requests: %v", requests)
	}
	assertTreeUnchanged(t, before, root, "offline verify")
	for _, command := range []string{"realize", "check"} {
		requests = nil
		run(1, command)
		if !slices.Equal(requests, []string{archiveURL}) {
			t.Fatalf("offline %s requests = %v", command, requests)
		}
		assertTreeUnchanged(t, before, root, "offline "+command)
	}
	requests = nil
	offline = false
	run(0, "realize")
	run(0, "check")
	if !slices.Equal(requests, []string{archiveURL, archiveURL}) {
		t.Fatalf("locked replay requests = %v", requests)
	}
	assertTreeUnchanged(t, before, root, "locked replay and check")
	tip = candidate
	out := run(1, "update", skillSource, "--json")
	var refusal struct {
		OK    bool `json:"ok"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &refusal); err != nil {
		t.Fatalf("decode update refusal %q: %v", out, err)
	}
	if refusal.OK || refusal.Error.Code != "artifact_not_in_package" ||
		!strings.Contains(refusal.Error.Message, `skill "advocate" is missing`) ||
		!strings.Contains(refusal.Error.Message, skillSource) ||
		!strings.Contains(refusal.Error.Message, candidate) {
		t.Fatalf("unexpected update refusal: %s", out)
	}
	assertTreeUnchanged(t, before, root, "selected skill disappeared at update")
	if out := run(1, "install", "skills-sh:acme/demo#missing@"+commit); !strings.Contains(out, `skill "missing" is missing`) {
		t.Fatal(out)
	}
	assertTreeUnchanged(t, before, root, "missing selection")
	files[1].body = "changed support file\n"
	archive = journeyPlainArchive(t, "repo", files)
	if out := run(1, "realize"); !strings.Contains(out, "content hash mismatch") {
		t.Fatal(out)
	}
	assertTreeUnchanged(t, before, root, "changed archive at locked commit")
	requests = nil
	run(0, "uninstall", skillSource)
	state, err = dependency.LoadState(root)
	if err != nil || len(state.Project.Dependencies) != 0 || len(state.Lock.Dependencies) != 0 || len(requests) != 0 {
		t.Fatalf("uninstalled state = %+v, requests = %v, error = %v", state, requests, err)
	}
	for _, name := range []string{"SKILL.md", "scripts/example"} {
		if _, err := os.Stat(filepath.Join(root, native, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("uninstalled %s: %v", name, err)
		}
	}
}

func TestSkillsSHCLI(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	remote := dependencytest.NewRemote()
	gitPkg := newJourneyPackage(t, "acme/demo", "1.0.0")
	remote.Latest[gitPkg.source] = dependency.Release{ID: 1, Tag: gitPkg.tag}
	remote.Commits[gitPkg.source+"@refs/tags/"+gitPkg.tag] = gitPkg.commit
	remote.Archives[gitPkg.source+"@"+gitPkg.commit] = gitPkg.archive
	npm := newJourneyNPMRegistry(t)
	npm.seed("1.2.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "1.2.0", "support")))
	f := &skillFixture{Remote: remote, t: t, tip: a}
	run := func(exit int, args ...string) string { t.Helper(); return ffaRun(t, f, root, exit, args...) }
	before := snapshotProjectTree(t, root)
	for _, bad := range []string{"skills-sh:acme/demo", "skills-sh:Acme/demo#slug", "skills-sh:https://github.com/acme/demo#slug", "skills-sh:acme/demo#Show-Me", skillSource + ",other", skillSource + "*", skillSource + "@", skillSource + "@latest", skillSource + "@" + a[:12], skillSource + "@" + strings.ToUpper(a), skillSource + "@1.2.3", skillSource + "@" + a + "@" + b} {
		run(2, "install", bad, "--agent", "codex", "--non-interactive")
	}
	if f.lookups != 0 || len(f.reads) != 0 {
		t.Fatalf("invalid input reached provider")
	}
	assertTreeUnchanged(t, before, root, "invalid operands")
	run(0, "install", skillSource, "--agent", "codex", "--freshness", "none", "--non-interactive", "--lock-only")
	if f.lookups != 1 || !slices.Equal(f.reads, []string{"advocate@" + a}) {
		t.Fatalf("latest calls = %d, %v", f.lookups, f.reads)
	}
	sibling := "skills-sh:acme/demo#other"
	run(0, "install", sibling+"@"+a, "--lock-only")
	run(0, "install", journeyNPMSource+"@1.2.0", "--lock-only")
	run(0, "install", gitPkg.source, "--lock-only")
	run(0, "realize")
	run(0, "check")
	if output := run(0, "list"); !strings.Contains(output, skillSource+" "+a+" (tracks latest)") {
		t.Fatal(output)
	}
	skillName, err := adapter.NativeArtifactName(skillSource, "advocate")
	if err != nil {
		t.Fatal(err)
	}
	support := filepath.Join(".codex", "skills", skillName, "support")
	ffaAssertFile(t, root, support, a, 0755)
	original := snapshotProjectTree(t, root)
	f.tip = b
	f.lookups, f.reads = 0, nil
	output := run(0, "outdated", "--json")
	if !strings.Contains(output, b) || !strings.Contains(output, a) || f.lookups != 1 || len(f.reads) != 0 {
		t.Fatalf("outdated %s, calls %d %v", output, f.lookups, f.reads)
	}
	if out := run(2, "install", skillSource+"@"+a, "--hold"); !strings.Contains(out, "--pin") {
		t.Fatal(out)
	}
	if out := run(2, "install", skillSource+"@"+a); !strings.Contains(out, "--pin") || strings.Contains(out, "--hold") {
		t.Fatal(out)
	}
	f.changed = true
	if out := run(1, "install", skillSource+"@"+a, "--pin"); !strings.Contains(out, "content hash mismatch") {
		t.Fatal(out)
	}
	f.changed = false
	f.onRead = func(string, string) error { return errors.New("selected skill unavailable") }
	run(1, "update", skillSource)
	f.onRead = nil
	assertTreeUnchanged(t, original, root, "failed state operations")
	run(0, "update", skillSource, "--dry-run")
	assertTreeUnchanged(t, original, root, "dry run")
	f.lookups, f.reads = 0, nil
	f.onRead = func(string, string) error { f.tip = a; return nil }
	run(0, "update", skillSource, "--lock-only")
	if f.lookups != 1 || !slices.Equal(f.reads, []string{"advocate@" + b}) {
		t.Fatalf("update calls = %d %v", f.lookups, f.reads)
	}
	f.onRead = nil
	run(0, "realize")
	ffaAssertFile(t, root, support, b, 0755)
	f.reads = nil
	f.lookups = 0
	run(0, "install", skillSource+"@"+b, "--pin", "--lock-only")
	run(0, "update", skillSource, "--lock-only")
	run(0, "outdated")
	if f.lookups != 0 || !slices.Equal(f.reads, []string{"advocate@" + b}) {
		t.Fatalf("pin calls = %d, %v", f.lookups, f.reads)
	}
	f.reads = nil
	run(0, "uninstall", skillSource)
	if slices.Contains(f.reads, "advocate@"+b) {
		t.Fatalf("uninstall read removed skill: %v", f.reads)
	}
	if _, err := os.Stat(filepath.Join(root, support)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed skill: %v", err)
	}
	for _, relative := range []string{".codex/skills/acr____skills-sh__acme__demo__other__other/support", journeyNPMSkillDir + "/SKILL.md", ".codex/skills/acr__acme__demo__advocate/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(root, relative)); err != nil {
			t.Fatal(err)
		}
	}
	run(0, "uninstall", sibling)
	state, err := dependency.LoadState(root)
	if err != nil || state.Project.SchemaVersion != 10 || state.Lock.SchemaVersion != 8 || state.Lock.Realization["schemaVersion"] != 4 {
		t.Fatalf("grades after last removal: %v/%v/%v, %v", state.Project.SchemaVersion, state.Lock.SchemaVersion, state.Lock.Realization["schemaVersion"], err)
	}

	t.Run("reconcile a missing lock row", func(t *testing.T) {
		f.lookups, f.reads = 0, nil
		missingRoot := t.TempDir()
		root := missingRoot
		run := func(exit int, args ...string) string { return ffaRun(t, f, root, exit, args...) }
		state := dependency.State{Project: dependency.Project{SchemaVersion: 11, Agents: []string{"codex"}, Freshness: "outdated", Dependencies: []dependency.Declaration{{Source: skillSource, Requested: "latest"}}}, Lock: dependency.Lockfile{SchemaVersion: 2}}
		if err := dependency.WriteState(root, state); err != nil {
			t.Fatal(err)
		}
		before := snapshotProjectTree(t, root)
		f.lookupErr = context.DeadlineExceeded
		offline := run(1, "freshness", "run", "--policy", "outdated")
		if !strings.Contains(offline, "freshness_offline") || f.lookups != 1 || len(f.reads) != 0 {
			t.Fatalf("offline missing lock: %q, lookups %d, reads %v", offline, f.lookups, f.reads)
		}
		// Start a fresh session outside the failure's throttle window.
		t.Setenv("ACR_STATE_HOME", t.TempDir())
		f.lookupErr, f.lookups = nil, 0
		notice := run(0, "freshness", "run", "--policy", "outdated")
		if !strings.Contains(notice, cli.ProjectCommand(root, "acr", "install")) || strings.Contains(notice, "acr update") || f.lookups != 1 || len(f.reads) != 0 {
			t.Fatalf("missing lock notice %q, lookups %d, reads %v", notice, f.lookups, f.reads)
		}
		if msg := run(2, "install", skillSource+"@"+f.tip); !strings.Contains(msg, "--pin") {
			t.Fatal(msg)
		}
		assertTreeUnchanged(t, before, root, "missing lock inspection")
		f.lookups = 0
		run(0, "install", "--lock-only")
		if f.lookups != 1 || !slices.Equal(f.reads, []string{"advocate@" + f.tip}) {
			t.Fatalf("bare install calls = %d %v", f.lookups, f.reads)
		}
		f.lookups, f.reads = 0, nil
		if msg := run(0, "outdated"); !strings.Contains(msg, "are current") || f.lookups != 1 || len(f.reads) != 0 {
			t.Fatalf("unchanged tip %q, calls %d %v", msg, f.lookups, f.reads)
		}
	})
}

func TestFreshnessWithMissingSkillLockReportsInstall(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "0")
	f := &skillFixture{Remote: dependencytest.NewRemote(), t: t, tip: strings.Repeat("a", 40)}
	ffaRun(t, f, root, 0, "install", skillSource, "--agent", "claude-code", "--agent", "grok", "--freshness", "install", "--non-interactive", "--lock-only")
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.SharedSkills = true
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	before := snapshotProjectTree(t, root)
	out := ffaRun(t, f, root, 4, "freshness", "run", "--policy", "install")
	if !strings.Contains(out, "acr install --project "+adapter.SingleQuote(root)) {
		t.Fatal(out)
	}
	assertTreeUnchanged(t, before, root, "freshness requiring explicit install")
	ffaRun(t, f, root, 0, "install", "--non-interactive")
	ffaRun(t, f, root, 0, "check")
}

func TestSkillsSHFreshnessTransaction(t *testing.T) {
	for _, failure := range []string{"success", "missing commit at replay", "changed digest at replay", "local edit", "concurrent project edit"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
			f := &skillFixture{Remote: dependencytest.NewRemote(), t: t, tip: a}
			run := func(exit int, args ...string) string { t.Helper(); return ffaRun(t, f, root, exit, args...) }
			run(0, "install", skillSource, "--agent", "codex", "--freshness", "install", "--non-interactive")
			run(0, "realize")
			const support = ".codex/skills/acr____skills-sh__acme__demo__advocate__advocate/support"
			if failure == "local edit" {
				if err := os.WriteFile(filepath.Join(root, support), []byte("user edit"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotProjectTree(t, root)
			f.lookups, f.reads, f.tip = 0, nil, b
			f.onRead = func(slug, commit string) error {
				if len(f.reads) == 2 {
					switch failure {
					case "missing commit at replay":
						return errors.New("locked commit unavailable")
					case "changed digest at replay":
						f.changed = true
					case "concurrent project edit":
						project := filepath.Join(root, dependency.ProjectFilename)
						data, err := os.ReadFile(project)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(project, append(data, []byte("# concurrent author\n")...), 0644); err != nil {
							t.Fatal(err)
						}
						before = snapshotProjectTree(t, root)
					}
				}
				return nil
			}
			exit := 1
			if failure == "success" {
				exit = 0
			}
			if failure == "local edit" {
				exit = 4
			}
			run(exit, "freshness", "run", "--policy", "install")
			if f.lookups != 1 || !slices.Equal(f.reads, []string{"advocate@" + b, "advocate@" + b}) {
				t.Fatalf("freshness calls = %d %v", f.lookups, f.reads)
			}
			if failure != "success" {
				assertTreeUnchanged(t, before, root, failure)
				return
			}
			ffaAssertFile(t, root, support, b, 0755)
			state, err := dependency.LoadState(root)
			if err != nil || state.Lock.Dependencies[0].Commit != b {
				t.Fatalf("published lock %v, %v", state.Lock.Dependencies, err)
			}
		})
	}

	t.Run("unmanaged destinations before realization", func(t *testing.T) {
		const parent = ".codex/skills/acr____skills-sh__acme__demo__advocate__advocate"
		const target = parent + "/SKILL.md"
		t.Run("matching locked output", func(t *testing.T) {
			for _, args := range [][]string{{"realize"}, {"install"}, {"freshness", "run", "--policy", "install"}} {
				root := t.TempDir()
				t.Setenv("ACR_STATE_HOME", t.TempDir())
				f := &skillFixture{Remote: dependencytest.NewRemote(), t: t, tip: strings.Repeat("a", 40)}
				ffaRun(t, f, root, 0, "install", skillSource, "--agent", "codex", "--freshness", "install", "--non-interactive", "--lock-only")
				body := "---\nname: advocate\ndescription: Selected skill fixture\n---\n" + f.tip + "\n"
				writeDocsFile(t, root, target, []byte(body), 0640)
				ffaRun(t, f, root, 0, args...)
				ffaAssertFile(t, root, target, body, 0644)
				ffaRun(t, f, root, 0, "check")
			}
		})

		for _, tc := range []struct {
			name, path, reason string
			directory          bool
		}{
			{"reserved skill", target, "", false},
			{"directory at skill", target, "is a directory", true},
			{"file at parent", parent, "expected a directory", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				t.Setenv("ACR_STATE_HOME", t.TempDir())
				f := &skillFixture{Remote: dependencytest.NewRemote(), t: t, tip: strings.Repeat("a", 40)}
				run := func(exit int, args ...string) string { t.Helper(); return ffaRun(t, f, root, exit, args...) }
				run(0, "install", skillSource, "--agent", "codex", "--freshness", "install", "--non-interactive", "--lock-only")
				if tc.directory {
					if err := os.MkdirAll(filepath.Join(root, tc.path), 0750); err != nil {
						t.Fatal(err)
					}
				} else {
					writeDocsFile(t, root, tc.path, []byte("user skill\n"), 0640)
				}
				before := snapshotProjectTree(t, root)
				f.tip = strings.Repeat("b", 40)
				if tc.reason == "" {
					// The selected skill has an exact reserved destination. Without a
					// ledger, a stale regular file there is recoverable.
					run(0, "freshness", "run", "--policy", "install", "--json")
					ffaAssertFile(t, root, target, "---\nname: advocate\ndescription: Selected skill fixture\n---\n"+f.tip+"\n", 0644)
					run(0, "check")
					return
				}

				output := run(4, "freshness", "run", "--policy", "install", "--json")
				command := "acr install --project " + adapter.SingleQuote(root)
				for _, want := range []string{"freshness_conflict", tc.path + ": " + tc.reason, command} {
					if !strings.Contains(output, want) {
						t.Fatalf("freshness omitted %q: %s", want, output)
					}
				}
				if strings.Contains(output, "acr realize") || strings.Contains(output, "--dry-run") || strings.Contains(output, "same command") {
					t.Fatalf("freshness gave a second recovery step: %s", output)
				}
				assertTreeUnchanged(t, before, root, "freshness conflict")
				for _, args := range [][]string{{"realize", "--dry-run"}, {"realize"}, {"install"}} {
					if out := run(4, args...); !strings.Contains(out, tc.path+": "+tc.reason) {
						t.Fatalf("%v omitted conflict: %s", args, out)
					}
					if args[0] == "realize" {
						assertTreeUnchanged(t, before, root, strings.Join(args, " "))
					}
				}
				if err := os.Rename(filepath.Join(root, tc.path), filepath.Join(root, "saved")); err != nil {
					t.Fatal(err)
				}
				run(0, "install")
				run(0, "check")
			})
		}
	})
}

func TestSkillsSHNumericIdentityRefusesUninstall(t *testing.T) {
	for _, pin := range []struct{ name, text string }{
		{"integer", strings.Repeat("1234567890", 4)},
		{"exponent", strings.Repeat("1", 36) + "e400"},
	} {
		quoted := fmt.Sprintf("%q", pin.text)
		for _, tc := range []struct{ name, requested, lockedRequest, commit string }{
			{"quoted pin", quoted, quoted, quoted},
			{"numeric project request", pin.text, quoted, quoted},
			{"numeric lock request", quoted, pin.text, quoted},
			{"numeric lock commit", quoted, quoted, pin.text},
		} {
			t.Run(pin.name+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				project := fmt.Sprintf("schemaVersion: 11\ndependencies:\n  - source: %s\n    requested: %s\n", skillSource, tc.requested)
				lock := fmt.Sprintf("schemaVersion: 9\ndependencies:\n  - source: %s\n    requested: %s\n    kind: commit\n    commit: %s\n    contentHash: sha256:%s\n", skillSource, tc.lockedRequest, tc.commit, strings.Repeat("a", 64))
				writeDocsFile(t, root, dependency.ProjectFilename, []byte(project), 0640)
				writeDocsFile(t, root, dependency.LockFilename, []byte(lock), 0600)
				remote := dependencytest.NewRemote()
				if tc.name == "quoted pin" {
					state, err := dependency.LoadState(root)
					if err != nil {
						t.Fatal(err)
					}
					if err := dependency.WriteState(root, state); err != nil {
						t.Fatal(err)
					}
					if out := ffaRun(t, remote, root, 0, "list"); !strings.Contains(out, skillSource+" "+pin.text+" (pinned)") {
						t.Fatal(out)
					}
					return
				}
				before := snapshotProjectTree(t, root)
				for _, args := range [][]string{{"list"}, {"uninstall", skillSource}} {
					exit := cli.ExitOperational
					if args[0] == "uninstall" && tc.requested == quoted {
						exit = cli.ExitConflict // A damaged lock prevents safe removal.
					}
					if out := ffaRun(t, remote, root, exit, args...); !strings.Contains(out, "requires a string") {
						t.Fatal(out)
					}
					assertTreeUnchanged(t, before, root, args[0])
				}
			})
		}
	}
}

func TestSkillsSHSubsetCarriesRetiredOwnership(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	f := &skillFixture{Remote: dependencytest.NewRemote(), t: t, tip: strings.Repeat("e", 40)}
	run := func(exit int, args ...string) string { t.Helper(); return ffaRun(t, f, root, exit, args...) }
	run(0, "install", skillSource, "--agent", "codex", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	run(0, "realize")
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Dependencies = nil
	state.Lock.Dependencies = nil
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	f.reads = nil
	run(0, "realize", "--agent", "codex")
	state, err = dependency.LoadState(root)
	if err != nil || state.Project.SchemaVersion != 2 || state.Lock.SchemaVersion != 9 || state.Lock.Realization["schemaVersion"] != 5 {
		t.Fatalf("retained ownership: %v, %v", state, err)
	}
	const native = "skills/acr____skills-sh__acme__demo__advocate__advocate/support"
	ffaAssertFile(t, root, filepath.Join(".claude", native), f.tip, 0755)
	if _, err := os.Stat(filepath.Join(root, ".codex", native)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("codex target remains: %v", err)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		data, err := os.ReadFile(filepath.Join(root, ".agents", ".acr-applied.json"))
		if err != nil {
			t.Fatal(err)
		}
		ledger, err := realize.DecodeAppliedReceipt(data)
		if err != nil || ledger.SchemaVersion != 5 {
			t.Fatalf("unexpected applied receipt ledger: schema %d, error %v", ledger.SchemaVersion, err)
		}
	}
	before := snapshotProjectTree(t, root)
	run(0, "realize", "--dry-run")
	run(0, "list")
	assertTreeUnchanged(t, before, root, "retained ownership inspection")
	run(0, "realize")
	state, err = dependency.LoadState(root)
	if err != nil || state.Lock.SchemaVersion != 2 || len(f.reads) != 0 {
		t.Fatalf("final removal: grade %d, reads %v, error %v", state.Lock.SchemaVersion, f.reads, err)
	}
}

func TestSkillsSHFreshnessWithLocalRefresh(t *testing.T) {
	t.Run("apply", func(t *testing.T) { refreshLocalSkill(t, false) })
	t.Run("retry after moving a personal skill", func(t *testing.T) { refreshLocalSkill(t, true) })
}

func refreshLocalSkill(t *testing.T, occupied bool) {
	root := t.TempDir()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	f := &skillFixture{Remote: dependencytest.NewRemote(), t: t, tip: strings.Repeat("e", 40)}
	run := func(exit int, args ...string) string { t.Helper(); return ffaRun(t, f, root, exit, args...) }
	run(0, "install", skillSource, "--agent", "codex", "--freshness", "install", "--non-interactive")
	local := t.TempDir()
	pkg := newJourneyPackage(t, "local/example", "1.0.0")
	if err := dependency.ExtractPackageArchive(pkg.archive, local); err != nil {
		t.Fatal(err)
	}
	run(0, "install", "file:"+local, "--lock-only")
	if err := os.WriteFile(filepath.Join(local, "rules", "boundaries.md"), []byte("# Updated local guidance\n"), 0644); err != nil {
		t.Fatal(err)
	}
	f.tip = strings.Repeat("f", 40)
	if occupied {
		const blocked = ".codex/skills/acr__local__example__advocate/SKILL.md"
		writeDocsFile(t, root, blocked, []byte("personal skill"), 0644)
		out := run(4, "freshness", "run", "--policy", "install")
		if !strings.Contains(out, blocked+": differs from what ACR would write") || !strings.Contains(out, "acr install --project "+adapter.SingleQuote(root)) {
			t.Fatal(out)
		}
		if err := os.Rename(filepath.Join(root, blocked), filepath.Join(root, "saved.md")); err != nil {
			t.Fatal(err)
		}
		run(0, "install")
	} else {
		run(0, "freshness", "run", "--policy", "install")
	}
	run(0, "check")
	ffaAssertFile(t, root, ".codex/skills/acr____skills-sh__acme__demo__advocate__advocate/support", f.tip, 0755)
	// A new machine cannot refresh the same local declaration without its grant.
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	before := snapshotProjectTree(t, root)
	run(1, "freshness", "run", "--policy", "install")
	assertTreeUnchanged(t, before, root, "unauthorized local refresh")
}
