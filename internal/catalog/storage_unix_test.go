//go:build darwin || linux

package catalog

import (
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// Limit only a child process so other tests can still write temporary files.
func TestRefreshDefersFailedExtractionWrite(t *testing.T) {
	const child = "ACR_TEST_EXTRACTION_FILE_LIMIT"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRefreshDefersFailedExtractionWrite$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("limited extraction: %v\n%s", err, out)
		}
		return
	}
	github := newFakeGitHub(t)
	repo := github.repository("owner/plugin", 10)
	github.publish(repo, "1.0.0", []string{""})
	prior := listedCatalog(10, "github:owner/plugin")
	signal.Ignore(syscall.SIGXFSZ)
	var original syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
		t.Fatal(err)
	}
	limit := original
	limit.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
			t.Errorf("restore file size limit: %v", err)
		}
	})
	next, report := refresh(t, prior, testOptions(github, &fakeClock{now: fixtureNow}))
	if !next.Partial || !reflect.DeepEqual(next.Plugins, prior.Plugins) || report.Counts["deferred.storage"] != 1 || !strings.Contains(strings.Join(report.Alerts, " "), "temporary storage") {
		t.Fatalf("rows=%v report=%v", sources(next), report)
	}
}
