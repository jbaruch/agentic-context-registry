package versioncheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassifyGoDirectoryPrecedence(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	local := func(path string) string { return filepath.Join(root, filepath.FromSlash(path)) }
	for _, path := range []string{"srv/gobin", "srv/bin", "bin", "home/u/go/bin", "first/bin", "second/bin"} {
		if err := os.MkdirAll(local(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	alias := local("go-bin-link")
	if err := os.Symlink(local("srv/gobin"), alias); err != nil {
		t.Fatal(err)
	}
	// Keep ".." in the input so the classifier has to apply Go's lexical cleaning.
	gobinWithParent := alias + filepath.FromSlash("/../bin")

	tests := []struct {
		name string
		env  Environment
		want Installation
	}{
		{name: "binary named Cellar is not a cellar", env: Environment{Executable: local("opt/tools/Cellar"), Home: local("home/u")}, want: InstallationDirect},
		{name: "cellar as a prefix is not a component", env: Environment{Executable: local("opt/Cellars/acr"), Home: local("home/u")}, want: InstallationDirect},
		{name: "GOBIN", env: Environment{Executable: local("srv/gobin/acr"), GOBIN: local("srv/gobin"), GOPATH: local("home/u/go"), Home: local("home/u")}, want: InstallationGo},
		{name: "GOBIN with trailing separator", env: Environment{Executable: local("srv/gobin/acr"), GOBIN: local("srv/gobin") + string(filepath.Separator)}, want: InstallationGo},
		{name: "symlinked GOBIN", env: Environment{Executable: local("srv/gobin/acr"), GOBIN: alias}, want: InstallationGo},
		{name: "GOBIN cleans parent before resolving symlink", env: Environment{Executable: local("bin/acr"), GOBIN: gobinWithParent}, want: InstallationGo},
		{name: "GOBIN excludes path reached by resolving symlink first", env: Environment{Executable: local("srv/bin/acr"), GOBIN: gobinWithParent}, want: InstallationDirect},
		{name: "missing GOBIN does not fall through", env: Environment{Executable: local("first/bin/acr"), GOBIN: local("missing"), GOPATH: local("first")}, want: InstallationDirect},
		{name: "GOBIN set excludes GOPATH bin", env: Environment{Executable: local("home/u/go/bin/acr"), GOBIN: local("srv/gobin"), GOPATH: local("home/u/go"), Home: local("home/u")}, want: InstallationDirect},
		{name: "GOPATH bin", env: Environment{Executable: local("home/u/go/bin/acr"), GOPATH: local("home/u/go"), Home: local("home/u")}, want: InstallationGo},
		{name: "GOPATH list uses its first entry", env: Environment{Executable: local("first/bin/acr"), GOPATH: local("first") + string(filepath.ListSeparator) + local("second")}, want: InstallationGo},
		{name: "GOPATH list ignores later entries", env: Environment{Executable: local("second/bin/acr"), GOPATH: local("first") + string(filepath.ListSeparator) + local("second")}, want: InstallationDirect},
		{name: "GOPATH set excludes HOME go bin", env: Environment{Executable: local("home/u/go/bin/acr"), GOPATH: local("elsewhere"), Home: local("home/u")}, want: InstallationDirect},
		{name: "HOME go bin", env: Environment{Executable: local("home/u/go/bin/acr"), Home: local("home/u")}, want: InstallationGo},
		{name: "sibling directory sharing the prefix", env: Environment{Executable: local("home/u/go/binx/acr"), Home: local("home/u")}, want: InstallationDirect},
		{name: "hyphenated sibling sharing the prefix", env: Environment{Executable: local("home/u/go/bin-acr/acr"), Home: local("home/u")}, want: InstallationDirect},
		{name: "nested beneath the bin directory", env: Environment{Executable: local("home/u/go/bin/nested/acr"), Home: local("home/u")}, want: InstallationDirect},
		{name: "bin directory itself is not a binary", env: Environment{Executable: local("home/u/go/bin"), Home: local("home/u")}, want: InstallationDirect},
		{name: "direct download in usr local bin", env: Environment{Executable: local("usr/local/bin/acr"), Home: local("home/u")}, want: InstallationDirect},
		{name: "direct download with no home", env: Environment{Executable: local("tmp/acr")}, want: InstallationDirect},
		{name: "unresolvable", env: Environment{Home: local("home/u")}, want: InstallationUnknown},
		{name: "relative path is unresolvable", env: Environment{Executable: "acr", Home: local("home/u")}, want: InstallationUnknown},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := Classify(test.env); got != test.want {
				t.Fatalf("Classify(%+v) = %q, want %q", test.env, got, test.want)
			}
		})
	}
}

const tapReceipt = `{"source":{"tap":"jbaruch/agentic-context-registry"},"extra":true}`

func TestClassifyRequiresSameKegTapReceipt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		receipt string
		setup   func(string) error
		want    Installation
	}{
		{name: "matching tap without Homebrew links", receipt: tapReceipt, want: InstallationHomebrew},
		{name: "unrelated Cellar without a receipt", want: InstallationDirect},
		{name: "other tap", receipt: `{"source":{"tap":"homebrew/core"}}`, want: InstallationDirect},
		{name: "missing tap", receipt: `{"tap":"jbaruch/agentic-context-registry"}`, want: InstallationDirect},
		{name: "invalid tap type", receipt: `{"source":{"tap":42}}`, want: InstallationDirect},
		{name: "malformed receipt", receipt: `{"source":`, want: InstallationDirect},
		{name: "trailing data", receipt: tapReceipt + "{}", want: InstallationDirect},
		{name: "oversized receipt", receipt: tapReceipt + strings.Repeat(" ", 64*1024), want: InstallationDirect},
		{name: "receipt is a directory", setup: func(path string) error { return os.Mkdir(path, 0o700) }, want: InstallationDirect},
		{name: "matching receipt in a different keg", setup: func(path string) error {
			other := filepath.Join(filepath.Dir(filepath.Dir(path)), "0.2.0")
			if err := os.Mkdir(other, 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(other, filepath.Base(path)), []byte(tapReceipt), 0o600)
		}, want: InstallationDirect},
		{name: "symlinked receipt outside the keg", setup: func(path string) error {
			target := filepath.Join(filepath.Dir(filepath.Dir(path)), "foreign.json")
			if err := os.WriteFile(target, []byte(tapReceipt), 0o600); err != nil {
				return err
			}
			return os.Symlink(target, path)
		}, want: InstallationDirect},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			keg := filepath.Join(t.TempDir(), "Cellar", "acr", "0.2.1")
			executable := filepath.Join(keg, "bin", "acr")
			if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(keg, "INSTALL_RECEIPT.json")
			if test.receipt != "" {
				if err := os.WriteFile(path, []byte(test.receipt), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.setup != nil {
				if err := test.setup(path); err != nil {
					t.Fatal(err)
				}
			}
			if got := Classify(Environment{Executable: executable}); got != test.want {
				t.Fatalf("Classify() = %q, want %q", got, test.want)
			}
		})
	}
}

// TestRenderNamesBothVersionsAndTheMatchingCommand pins the exact line for
// every installation, byte for byte, including the trailing newline and the
// absence of a dangling space when there is no command to name.
func TestRenderNamesBothVersionsAndTheMatchingCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		installation Installation
		want         string
	}{
		{name: "homebrew", installation: InstallationHomebrew, want: "acr 0.2.0 is available (you have 0.1.0). Upgrade: brew upgrade jbaruch/agentic-context-registry/acr\n"},
		{name: "go", installation: InstallationGo, want: "acr 0.2.0 is available (you have 0.1.0). Upgrade: go install github.com/jbaruch/agentic-context-registry/cmd/acr@latest\n"},
		{name: "direct", installation: InstallationDirect, want: "acr 0.2.0 is available (you have 0.1.0). Upgrade: download https://github.com/jbaruch/agentic-context-registry/releases/latest and verify it as described in https://github.com/jbaruch/agentic-context-registry/blob/main/docs/install.md\n"},
		{name: "unknown", installation: InstallationUnknown, want: "acr 0.2.0 is available (you have 0.1.0).\n"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := Render("0.1.0", "v0.2.0", test.installation)
			if got != test.want {
				t.Fatalf("Render() = %q, want %q", got, test.want)
			}
			if strings.Count(got, "\n") != 1 {
				t.Fatalf("Render() = %q, want exactly one line", got)
			}
		})
	}
}

// TestProcessEnvironmentReadsTheVariablesGoInstallReads proves the shipped
// detection reads GOBIN, GOPATH and HOME from the process, never from a go
// env subprocess, and resolves the test binary's own path.
func TestProcessEnvironmentReadsTheVariablesGoInstallReads(t *testing.T) {
	t.Setenv("GOBIN", "/injected/gobin")
	t.Setenv("GOPATH", "/injected/gopath")
	t.Setenv("HOME", "/injected/home")

	env := ProcessEnvironment()
	if env.GOBIN != "/injected/gobin" || env.GOPATH != "/injected/gopath" || env.Home != "/injected/home" {
		t.Fatalf("ProcessEnvironment() = %+v, want the injected variables", env)
	}
	if env.Executable == "" || !filepath.IsAbs(env.Executable) {
		t.Fatalf("ProcessEnvironment().Executable = %q, want the resolved test binary", env.Executable)
	}
}
