package realizeapp

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// These are the surfaces on which a missing ledger can strand package output.
// A native name identifies a candidate. It never authorizes deletion.
var nativeSurfaces = map[string]struct {
	root, config string
	format       adapter.ConfigFormat
}{
	"claude-code": {".claude", ".claude/settings.json", adapter.ConfigJSON},
	"codex":       {".codex", ".codex/config.toml", adapter.ConfigTOML},
	"cursor":      {".cursor", ".cursor/hooks.json", adapter.ConfigJSON},
	"antigravity": {".agent", ".agent/hooks.json", adapter.ConfigJSON},
	"grok":        {".grok", ".grok/hooks/acr.json", adapter.ConfigJSON},
	"copilot":     {".github", ".github/hooks/acr.json", adapter.ConfigJSON},
}

// ACR reserves package/artifact names and its 64-hex compact form.
var compactArtifactName = regexp.MustCompile(`^acr____(?:skills-sh__|tessl__)?[0-9a-f]{64}$`)

func reservedArtifactName(name string) bool {
	return strings.Count(name, "__") >= 3 || compactArtifactName.MatchString(name)
}

var blockReference = regexp.MustCompile(`(?m)^<!-- acr:begin id=[a-f0-9]{64} source=([^ ]+) artifact=([^ ]+) adapter=([^ ]+) `)

type nativeTrace struct {
	path, name, source string
	hook               bool
	unrecordedHook     bool
	missingExecutable  string
	skillSupport       bool
	runtimeCache       bool
}

func nativeHookTraces(snapshot adapter.EntrySnapshot, agents []string, mode realize.Mode, ledger realize.Ledger) ([]nativeTrace, error) {
	var traces []nativeTrace
	// A registered hook can outlive its executable even when the config
	// and package are still recorded.
	configs := map[string][]realize.Entry{}
	if mode == realize.ModeCheck {
		for _, target := range ledger.Targets {
			if hasStructuredEntry(target.Entries) {
				configs[target.Path] = target.Entries
			}
		}
	}
	for _, agent := range agents {
		surface, ok := nativeSurfaces[agent]
		if !ok {
			continue
		}
		file, err := snapshot.ReadFile(surface.config)
		// Claude may import its instructions through a linked .claude directory.
		// ACR cannot create native files below that link. Check the resolved
		// Markdown host separately, as the instruction compiler does.
		var linked *realize.NonDirectoryParentError
		if mode == realize.ModeCheck && agent == "claude-code" && errors.As(err, &linked) && linked.Path == surface.root {
			continue
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if !bytes.Contains(file.Content, []byte("acr__")) && !bytes.ContainsRune(file.Content, '\\') {
			continue
		}
		refs, _, err := inspectHooks(agent, file.Content, configs[surface.config]...)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			name := ref.Name
			trace := nativeTrace{path: surface.config, name: name, hook: true, unrecordedHook: mode == realize.ModeCheck && !ref.Recorded}
			for _, entry := range configs[surface.config] {
				if entry.Adapter != agent || !traceMatchesEntry(trace, entry) {
					continue
				}
				executable := surface.root + "/hooks/" + name + "/" + adapter.SourceBasename(entry.SourcePath)
				exists, err := snapshot.EntryExists(executable)
				if err != nil {
					return nil, err
				}
				if !exists {
					trace.missingExecutable = executable
				}
				break
			}
			traces = append(traces, trace)
		}
	}
	return traces, nil
}

func nativeTraces(snapshot *adapter.RootSnapshot, agents []string, shared bool, mode realize.Mode, ledger realize.Ledger) ([]nativeTrace, error) {
	traces, err := nativeHookTraces(snapshot, agents, mode, ledger)
	if err != nil {
		return nil, err
	}
	dirs := nativeSkillDirs(agents, shared)
	for _, agent := range agents {
		surface, ok := nativeSurfaces[agent]
		if !ok {
			continue
		}
		dirs = append(dirs, surface.root+"/hooks")
		if agent == "cursor" || agent == "codex" || agent == "claude-code" {
			dirs = append(dirs, surface.root+"/scripts")
		}
		if agent == "cursor" {
			dirs = append(dirs, surface.root+"/rules")
		}
	}
	files, err := nativeFileTraces(snapshot, dirs, mode)
	if err != nil {
		return nil, err
	}
	traces = append(traces, files...)
	// A rule bundle can live in an imported instruction file. Follow the
	// same project-confined host graph used by the Markdown compiler.
	if slices.ContainsFunc(agents, func(id string) bool { return id != "cursor" && id != "antigravity" }) {
		hosts, err := adapter.NativeInstructionHosts(snapshot, agents)
		if err != nil {
			return nil, err
		}
		graph, err := discoverNativeHosts(snapshot, hosts)
		if err != nil {
			return nil, err
		}
		for _, host := range graph {
			file, err := snapshot.ReadFile(host)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !bytes.Contains(file.Content, []byte("<!-- acr:begin ")) {
				continue
			}
			for _, match := range blockReference.FindAllSubmatch(file.Content, -1) {
				if slices.Contains(agents, string(match[3])) {
					traces = append(traces, nativeTrace{path: host, source: string(match[1]), name: string(match[2])})
				}
			}
		}
	}
	return traces, nil
}

func nativeFileTraces(snapshot adapter.DirectorySnapshot, dirs []string, mode realize.Mode) ([]nativeTrace, error) {
	var traces []nativeTrace
	for _, dir := range dirs {
		entries, err := snapshot.ReadDir(dir)
		var linked *realize.NonDirectoryParentError
		if errors.Is(err, fs.ErrNotExist) || mode == realize.ModeCheck && errors.As(err, &linked) && linked.Path == ".claude" {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := path.Base(entry.Path)
			if !strings.HasPrefix(name, "acr__") {
				continue
			}
			if dir == ".cursor/rules" {
				stem, ok := strings.CutSuffix(name, ".mdc")
				if ok && !entry.Mode.IsDir() && reservedArtifactName(stem) {
					traces = append(traces, nativeTrace{path: entry.Path, name: stem})
				}
				continue
			}
			if !reservedArtifactName(name) {
				continue
			}
			if !entry.Mode.IsDir() {
				if entry.Mode&fs.ModeSymlink != 0 {
					traces = append(traces, nativeTrace{path: entry.Path, name: name})
				}
				continue
			}
			files, err := adapter.WalkSnapshot(snapshot, entry.Path)
			if err != nil {
				return nil, err
			}
			caches := adapter.PythonBytecodePaths(files)
			for _, file := range files {
				if !file.Mode.IsDir() {
					traces = append(traces, nativeTrace{path: file.Path, name: name, runtimeCache: caches[file.Path], skillSupport: path.Base(dir) == "skills" && file.Path != entry.Path+"/SKILL.md"})
				}
			}
		}
	}
	return traces, nil
}

func nativeSkillDirs(agents []string, shared bool) []string {
	var dirs []string
	if shared {
		dirs = append(dirs, realize.SharedSurfaceRoot)
	}
	for _, agent := range agents {
		if surface, ok := nativeSurfaces[agent]; ok && agent != "antigravity" {
			dirs = append(dirs, surface.root+"/skills")
		}
	}
	return dirs
}

func (trace nativeTrace) from(source string) bool {
	if trace.source != "" {
		return trace.source == source
	}
	prefix, err := adapter.NativeArtifactName(source, "")
	return err == nil && strings.HasPrefix(trace.name, prefix)
}

func discoverNativeHosts(snapshot adapter.Snapshot, roots []string) ([]string, error) {
	hasImport := false
	for _, name := range roots {
		file, err := snapshot.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if bytes.ContainsRune(file.Content, '@') {
			hasImport = true
			break
		}
	}
	if !hasImport {
		return roots, nil
	}
	graph, err := preserve.DiscoverIncludeGraphSnapshot(snapshot, roots...)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool)
	for _, name := range roots {
		names[name] = true
	}
	for _, edge := range graph.Edges {
		if slices.ContainsFunc(roots, func(root string) bool { return graph.Reachable(root, edge.To) }) {
			names[edge.To] = true
		}
	}
	return slices.Sorted(maps.Keys(names)), nil
}

func inspectHooks(agent string, content []byte, entries ...realize.Entry) ([]preserve.NativeHookReference, bool, error) {
	surface := nativeSurfaces[agent]
	return preserve.InspectNativeHooks(surface.config, content, surface.format, surface.root+"/hooks", entries)
}
