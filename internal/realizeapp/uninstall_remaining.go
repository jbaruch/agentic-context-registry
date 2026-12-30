package realizeapp

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// remainingOutputs reports recognizable names independently of the current
// agent selection. The search grants no authority to remove a match.
func remainingOutputs(root *os.Root, source string, recorded realize.Ledger) ([]string, error) {
	prefix, err := adapter.NativeArtifactName(source, "")
	if err != nil {
		return nil, err
	}
	type match struct{ path, id string }
	known := make(map[match]bool)
	for _, target := range recorded.Targets {
		for _, entry := range target.Entries {
			if entry.Source != source {
				continue
			}
			for p := target.Path; p != "."; p = path.Dir(p) {
				known[match{p, entry.ArtifactID}] = true
			}
		}
	}
	wanted := func(p, id string) bool {
		return !known[match{p, id}] && !(source == freshness.Source && id == freshness.ArtifactID)
	}
	var remaining []string
	snapshot := adapter.SnapshotFromRoot(root)
	// Walk only the native surfaces. WalkDir never enters linked directories.
	dirs := strings.Fields(".claude/skills .claude/scripts .claude/hooks .codex/skills .codex/scripts .codex/hooks .cursor/skills .cursor/rules .cursor/scripts .cursor/hooks .agent/hooks .agents/skills .grok/skills .grok/hooks .github/skills .github/hooks")
	configs := strings.Fields(".claude/settings.json .codex/config.toml .cursor/hooks.json .agent/hooks.json .grok/hooks/acr.json .github/hooks/acr.json")
	hook := regexp.MustCompile(`(?:^|[^a-zA-Z0-9_-])` + regexp.QuoteMeta(prefix) + `([a-z][a-z0-9-]*)/`)
	err = fs.WalkDir(root.FS(), ".", func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if slices.Contains(dirs, path.Dir(p)) {
			id, found := strings.CutPrefix(path.Base(p), prefix)
			if path.Dir(p) == ".cursor/rules" {
				id = strings.TrimSuffix(id, ".mdc")
			}
			if found && nativeArtifactID.MatchString(id) && wanted(p, id) {
				remaining = append(remaining, p)
			}
		}
		if entry.IsDir() {
			for _, dir := range dirs {
				if p == "." || dir == p || strings.HasPrefix(dir, p+"/") {
					return nil
				}
			}
			return fs.SkipDir
		}
		if !entry.Type().IsRegular() || !slices.Contains(configs, p) {
			return nil
		}
		file, err := snapshot.ReadFile(p)
		if err != nil {
			return err
		}
		for _, match := range hook.FindAllSubmatch(file.Content, -1) {
			if wanted(p, string(match[1])) {
				remaining = append(remaining, p)
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	roots, err := adapter.CopilotInstructionHosts(snapshot)
	if err != nil {
		return nil, err
	}
	graph, err := preserve.DiscoverIncludeGraphSnapshot(snapshot, append(roots, "AGENTS.override.md")...)
	if err != nil {
		return nil, err
	}
	hosts := slices.Clone(graph.Roots)
	for _, edge := range graph.Edges {
		hosts = append(hosts, edge.To)
	}
	slices.Sort(hosts)
	marker := []byte(" source=" + source + " artifact=")
	for _, host := range slices.Compact(hosts) {
		file, err := snapshot.ReadFile(host)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for line := range bytes.Lines(file.Content) {
			_, tail, found := bytes.Cut(line, marker)
			id, _, _ := strings.Cut(string(tail), " ")
			if found && bytes.HasPrefix(line, []byte("<!-- acr:begin id=")) && wanted(host, id) {
				remaining = append(remaining, host)
				break
			}
		}
	}
	slices.Sort(remaining)
	return remaining, nil
}

var nativeArtifactID = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
