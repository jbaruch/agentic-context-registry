package main

import (
	"bytes"
	"errors"
	"go/build"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// TestInstallByReferenceSurvivesCatalogOutage installs an exact SHA while the
// catalog host and every other non-GitHub destination are down, and fails if
// acr asks for the catalog at all. It replaces http.DefaultTransport, so it
// does not run in parallel.
func TestInstallByReferenceSurvivesCatalogOutage(t *testing.T) {
	github := newInProcessJourneyGitHub(t)
	project := newJourneyProject(t, github)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)

	var mutex sync.Mutex
	var refused []string
	outage := selectedInstallTransport(func(request *http.Request) (*http.Response, error) {
		mutex.Lock()
		defer mutex.Unlock()
		refused = append(refused, request.URL.Host+request.URL.Path)
		return nil, errors.New("catalog outage: " + request.URL.Host + " is unreachable")
	})
	defaultTransport := http.DefaultTransport
	http.DefaultTransport = outage
	t.Cleanup(func() { http.DefaultTransport = defaultTransport })
	fixture := github.Transport() // in process: no socket, no default transport
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: selectedInstallTransport(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Host {
		case journeyAPIHost, journeyCodeloadHost, journeyAssetHost:
			return fixture.RoundTrip(request)
		}
		return outage.RoundTrip(request)
	})}))

	var stdout, stderr bytes.Buffer
	exit := runWith(client, strings.NewReader(""), &stdout, &stderr, []string{
		"install", alpha.source + "@" + alpha.commit, "--agent", "codex", "--freshness", "none", "--non-interactive", "--json", "--project", project.root,
	})

	if exit != 0 {
		t.Fatalf("install exit = %d\nstdout: %s\nstderr: %s", exit, &stdout, &stderr)
	}
	if len(refused) != 0 {
		t.Fatalf("install contacted hosts outside GitHub: %v", refused)
	}
	github.AssertNoUnknownRequests(t)
	locked := loadJourneyState(t, project).Lock.Dependencies
	if len(locked) != 1 || locked[0].Source != alpha.source || locked[0].Kind != dependency.ResolutionCommit || locked[0].Commit != alpha.commit {
		t.Fatalf("lock = %#v", locked)
	}
	skill := nativeSkillDirectory(".codex", alpha.fullName, "advocate")
	assertProjectFile(t, project, skill+"/SKILL.md", alpha.body(t, "skills/advocate/SKILL.md"), 0o644)
	if body := readProjectFile(t, project, "AGENTS.md"); !strings.Contains(body, "Verified facts only, revision 1.0.0.") {
		t.Fatalf("AGENTS.md lacks the installed rule: %s", body)
	}
}

// TestAcrDoesNotImportTheCatalog keeps install, update and realization free
// of the crawler at build time as well as at run time.
func TestAcrDoesNotImportTheCatalog(t *testing.T) {
	const module = "github.com/jbaruch/agentic-context-registry/"
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	queue := []string{"cmd/acr"}
	for len(queue) > 0 {
		relative := queue[0]
		queue = queue[1:]
		if seen[relative] {
			continue
		}
		seen[relative] = true
		if relative == "internal/catalog" {
			t.Fatal("cmd/acr imports internal/catalog")
		}
		pkg, err := build.ImportDir(filepath.Join(root, filepath.FromSlash(relative)), 0)
		if err != nil {
			t.Fatalf("import %s: %v", relative, err)
		}
		for _, imported := range pkg.Imports {
			if strings.HasPrefix(imported, module) {
				queue = append(queue, strings.TrimPrefix(imported, module))
			}
		}
	}
	if !seen["internal/dependency"] {
		t.Fatalf("import walk missed internal/dependency: %v", seen)
	}
}
