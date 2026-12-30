package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
	"github.com/jbaruch/agentic-context-registry/internal/migrateapp"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
	"github.com/jbaruch/agentic-context-registry/internal/setupapp"
)

func TestInstallSetupChoices(t *testing.T) {
	for _, agent := range setup.SupportedAgents() {
		t.Run(agent, func(t *testing.T) {
			p := newJourneyProject(t, nil)
			p.run(0, "install", "--agent", agent, "--freshness", "none", "--non-interactive", "--lock-only")
			if got := loadJourneyState(t, p).Project; !slices.Equal(got.Agents, []string{agent}) || got.Freshness != "none" {
				t.Fatalf("bare install saved %+v", got)
			}
		})
	}
	t.Run("matching subset", func(t *testing.T) {
		p := newJourneyProject(t, nil)
		p.run(0, "init", "--agent", "codex", "--agent", "cursor", "--freshness", "none")
		p.run(0, "install", minimalPluginArg(t), "--agent", "codex", "--freshness", "none", "--non-interactive")
		if got := loadJourneyState(t, p).Project; !slices.Equal(got.Agents, []string{"codex", "cursor"}) || len(got.Dependencies) != 1 {
			t.Fatalf("install saved %+v", got)
		}
	})
	t.Run("empty selection", func(t *testing.T) {
		p := newJourneyProject(t, nil)
		p.run(0, "install", "--freshness", "none")
		p.run(0, "install", minimalPluginArg(t), "--agent", "codex", "--non-interactive")
		if got := loadJourneyState(t, p).Project; !slices.Equal(got.Agents, []string{"codex"}) || len(got.Dependencies) != 1 {
			t.Fatalf("install saved %+v", got)
		}
	})
	t.Run("unattended", func(t *testing.T) {
		p := newJourneyProject(t, nil)
		p.run(0, "init", "--agent", "codex", "--freshness", "none")
		before := p.snapshot()
		run := p.run(2, "install", "../team plugin", "--agent=cursor", "--freshness", "outdated", "--non-interactive", "--lock-only")
		if !strings.Contains(run.stderr, "\nacr init") {
			t.Error(run.stderr)
		}
		for _, part := range []string{"acr init --agent codex --agent cursor --freshness outdated", "acr init --agent cursor --freshness outdated", "--project '" + p.root + "'", "acr install --non-interactive --lock-only", "-- '../team plugin'"} {
			if !strings.Contains(run.stderr, part) {
				t.Errorf("missing %q in %s", part, run.stderr)
			}
		}
		p.assertUnchanged(before, "unconfirmed selection")
		run = p.run(2, "install", "--agent", "cursor", "--non-interactive")
		if !strings.Contains(run.stderr, "acr init --agent codex --agent cursor") || strings.Contains(run.stderr, "--freshness") {
			t.Fatal(run.stderr)
		}
		p.assertUnchanged(before, "unconfirmed agent")
		run = p.run(2, "install", "--freshness", "outdated", "--json")
		if !strings.Contains(run.stderr, "acr init --agent codex --freshness outdated") || !strings.Contains(run.stderr, "acr install --json") {
			t.Fatal(run.stderr)
		}
		p.assertUnchanged(before, "unconfirmed policy")
	})
	t.Run("confirmed policy preview", func(t *testing.T) {
		p := newJourneyProject(t, nil)
		p.run(0, "init", "--agent", "codex", "--freshness", "none")
		before := p.snapshot()
		out := confirmInstall(t, p, "1\n", 0, "--freshness", "outdated", "--dry-run")
		if !strings.Contains(out, "would update") || !strings.Contains(out, "codex") {
			t.Fatal(out)
		}
		p.assertUnchanged(before, "confirmed preview")
	})
	for _, tc := range []struct {
		answer string
		agents []string
	}{
		{"1\n", []string{"codex", "cursor"}}, {"2\n", []string{"cursor"}}, {"", nil},
	} {
		t.Run("terminal "+strings.TrimSpace(tc.answer), func(t *testing.T) {
			p := newJourneyProject(t, nil)
			p.run(0, "init", "--agent", "codex", "--freshness", "none")
			before := p.snapshot()
			want := 0
			if tc.agents == nil {
				want = cli.ExitUsage
			}
			output := confirmInstall(t, p, tc.answer, want, minimalPluginArg(t), "--agent", "cursor", "--freshness", "outdated", "--lock-only")
			if tc.agents == nil {
				p.assertUnchanged(before, "cancelled install")
				return
			}
			state := loadJourneyState(t, p)
			if !slices.Equal(state.Project.Agents, tc.agents) || state.Project.Freshness != "outdated" || len(state.Lock.Dependencies) != 1 || !strings.Contains(output, "outdated") {
				t.Fatalf("project %+v, output %s", state.Project, output)
			}
		})
	}
}

func TestInstallLocalSetupDiagnostics(t *testing.T) {
	p := newJourneyProject(t, nil)
	before := p.snapshot()
	for _, source := range []string{"../absent", "file:" + filepath.Join(t.TempDir(), "regular")} {
		if path, ok := strings.CutPrefix(source, "file:"); ok {
			if err := os.WriteFile(path, []byte("regular"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		run := p.run(1, "install", source, "--agent", "codex", "--freshness", "none", "--non-interactive")
		if !strings.Contains(run.stderr, "Nothing was written") || !strings.Contains(run.stderr, "-- "+source) || !strings.Contains(run.stderr, "acr install --agent codex --freshness none") || strings.Contains(run.stderr, "acr uninstall") {
			t.Fatal(run.stderr)
		}
		p.assertUnchanged(before, "unavailable local source")
	}
	run := p.run(0, "install", minimalPluginArg(t), "--agent", "codex", "--freshness", "none", "--dry-run", "--json")
	if strings.Count(run.stdout, "local_dependency") != 1 || !strings.Contains(run.stdout, "Would authorize") || strings.Contains(run.stdout, "not authorized") || strings.Contains(run.stdout, "acr uninstall") {
		t.Fatal(run.stdout)
	}
	p.assertUnchanged(before, "preview")
}

func confirmInstall(t *testing.T, p *journeyProject, answer string, want int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	prompt := setupapp.NewTerminalPrompter(strings.NewReader(answer), &out, true)
	app := lockpolicy.NewApplication(setupapp.NewApplication(migrateapp.NewApplication(p.composedClient(), "test"), prompt, setup.Host{}))

	args = append(append([]string{"install"}, args...), "--project", p.root)
	code := cli.New(&out, &out, app, cli.Build{Version: "test"}).Run(t.Context(), args)
	if code != want || !strings.Contains(out.String(), "freshness") {
		t.Fatalf("install exit %d, want %d with prompt: %s", code, want, out.String())
	}
	return out.String()
}
