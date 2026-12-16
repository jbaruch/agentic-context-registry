// Package preserve implements preservation-safe compilation of shared agent
// instruction and configuration files.
package preserve

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const (
	CodeUnresolvedInclude = "unresolved_include"
	CodeDuplicateInclude  = "duplicate_include"
	CodeIncludeCycle      = "include_cycle"
	CodeInvalidInclude    = "invalid_include"
)

var errUnresolvedInclude = errors.New("does not resolve to a regular file")

// IncludeEdge records one recognized instruction include and its source line.
type IncludeEdge struct {
	From string
	To   string
	Line int
}

// Diagnostic is one deterministic include-graph finding. Chain contains the
// complete resolved path from a native root through the affected edge.
type Diagnostic struct {
	Code    string
	Path    string
	Line    int
	Message string
	Chain   []string
	nodes   []string
}

// IncludeGraph is the sorted graph rooted at every regular CLAUDE.md and
// AGENTS.md in a project. Graph findings remain available as warnings until a
// caller selects a root in the affected connected component.
type IncludeGraph struct {
	Roots         []string
	Edges         []IncludeEdge
	Diagnostics   []Diagnostic
	adjacent      map[string][]IncludeEdge
	excludedHosts map[string]bool
}

// GraphError reports graph findings that affect selected roots.
type GraphError struct {
	Diagnostics []Diagnostic
}

func (err *GraphError) Error() string {
	parts := make([]string, 0, len(err.Diagnostics))
	for _, diagnostic := range err.Diagnostics {
		location := diagnostic.Path
		if diagnostic.Line != 0 {
			location = fmt.Sprintf("%s:%d", location, diagnostic.Line)
		}
		parts = append(parts, fmt.Sprintf("%s: %s: %s", diagnostic.Code, location, diagnostic.Message))
	}
	return strings.Join(parts, "; ")
}

type projectFile struct {
	mode fs.FileMode
}

type projectFileReader func(string) ([]byte, error)

type scanFailure struct {
	path string
	err  error
}

// DiscoverIncludeGraph walks projectRoot without following symlinks and
// builds its native instruction include graph. Structural findings are
// returned on the graph; filesystem failures return an error.
func DiscoverIncludeGraph(projectRoot string) (_ *IncludeGraph, err error) {
	projectRoot, err = filepath.Abs(projectRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve project root: %w", err)
	}
	files, roots, err := indexProjectFiles(projectRoot)
	if err != nil {
		return nil, err
	}
	rooted, err := adapter.NewRootSnapshot(projectRoot)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rooted.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close project snapshot: %w", closeErr))
		}
	}()
	return discoverIncludeGraph(projectRoot, rooted, files, roots, nil, nil, func(relative string) ([]byte, error) {
		observed, err := rooted.ReadFile(relative)
		return observed.Content, err
	})
}

// DiscoverIncludeGraphSnapshot builds the native instruction include graph
// from the same read-only project snapshot used by adapters. Every additional
// root is read as it is on disk; a missing one is an unresolved include like
// any other.
func DiscoverIncludeGraphSnapshot(project adapter.Snapshot, additionalRoots ...string) (*IncludeGraph, error) {
	return discoverIncludeGraphSnapshot(project, nil, nil, additionalRoots...)
}

// DiscoverSelectedIncludeGraph builds the graph for a realization run, where
// selectedRoots are the instruction hosts this run writes.
//
// An include naming one of those hosts resolves even when the file is absent
// right now, because this run creates it. That is not a relaxation of include
// validation: deselecting every Markdown adapter removes an ACR-created host
// while a user's `@AGENTS.md` in another file survives, and reselecting has to
// discover the host before it can regenerate it. Without this the user would
// have to delete their own import to get their agents back. An include naming
// anything else that does not resolve is still a refusal.
func DiscoverSelectedIncludeGraph(project adapter.Snapshot, selectedRoots []string) (*IncludeGraph, error) {
	pending := make(map[string]bool, len(selectedRoots))
	for _, root := range selectedRoots {
		pending[root] = true
	}
	return discoverIncludeGraphSnapshot(project, pending, nil, selectedRoots...)
}

// ValidateInstructionCandidates checks imports against the hosts this realization will install.
func ValidateInstructionCandidates(project adapter.Snapshot, intents []realize.Intent) error {
	candidates := map[string][]byte{}
	var roots []string
	pending := map[string]bool{}
	for _, intent := range intents {
		if intent.Action == realize.ActionEnsure && (intent.Path == "AGENTS.md" || intent.Path == "CLAUDE.md") {
			roots = append(roots, intent.Path)
			pending[intent.Path] = true
			candidates[intent.Path] = intent.Content
		}
	}
	graph, err := discoverIncludeGraphSnapshot(project, pending, candidates, roots...)
	if err != nil {
		return err
	}
	return graph.ValidateSelected(roots)
}

func discoverIncludeGraphSnapshot(project adapter.Snapshot, pending map[string]bool, candidates map[string][]byte, additionalRoots ...string) (*IncludeGraph, error) {
	files, roots, failures, err := indexSnapshotFiles(project)
	if err != nil {
		return nil, err
	}
	roots = sortedUniqueStrings(append(roots, additionalRoots...))
	var projectRoot string
	rooted, ok := project.(*adapter.RootSnapshot)
	if ok {
		projectRoot = rooted.RootPath()
	}
	return discoverIncludeGraph(projectRoot, rooted, files, roots, pending, failures, func(relative string) ([]byte, error) {
		if content, ok := candidates[relative]; ok {
			return content, nil
		}
		if _, exists := files[relative]; !exists && pending[relative] {
			return nil, nil
		}
		observed, err := project.ReadFile(relative)
		return observed.Content, err
	})
}

func sortedUniqueStrings(values []string) []string {
	sort.Strings(values)
	result := values[:0]
	for _, value := range values {
		if len(result) == 0 || result[len(result)-1] != value {
			result = append(result, value)
		}
	}
	return result
}

func discoverIncludeGraph(projectRoot string, rooted *adapter.RootSnapshot, files map[string]projectFile, roots []string, pending map[string]bool, directoryFailures []scanFailure, readFile projectFileReader) (*IncludeGraph, error) {
	realRoot := projectRoot
	if projectRoot != "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(projectRoot)
		if err != nil {
			return nil, realize.WrapProjectAccessError("resolve project root for instruction scanning", err)
		}
	}
	graph := &IncludeGraph{
		Roots:         roots,
		adjacent:      make(map[string][]IncludeEdge),
		excludedHosts: make(map[string]bool),
	}
	if manifest, ok := files["tessl.json"]; ok && manifest.mode.IsRegular() {
		for filename := range files {
			if tesslOwnedInstructionPath(filename) {
				graph.excludedHosts[filename] = true
			}
		}
	}
	queue := append([]string(nil), roots...)
	incoming := make(map[string]IncludeEdge, len(queue))
	for _, root := range queue {
		incoming[root] = IncludeEdge{}
	}
	var readFailure scanFailure
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		file, exists := files[current]
		var content []byte
		if (exists && file.mode.IsRegular()) || pending[current] && !exists {
			var err error
			content, err = readFile(current)
			if err != nil {
				if readFailure.err == nil {
					readFailure = scanFailure{current, err}
				}
				continue
			}
		}
		if !utf8.Valid(content) {
			graph.addDiagnostic(Diagnostic{
				Code: CodeInvalidInclude, Path: current,
				Message: "instruction Markdown is not valid UTF-8",
				nodes:   []string{current},
			})
			continue
		}
		directives, scanDiagnostics := scanIncludeDirectives(current, content)
		for _, diagnostic := range scanDiagnostics {
			graph.addDiagnostic(diagnostic)
		}
		seenTargets := make(map[string]IncludeEdge)
		for _, directive := range directives {
			target, normalizeErr := normalizeIncludePath(realRoot, current, directive.token, files, rooted)
			if len(directoryFailures) != 0 || normalizeErr != nil {
				written := path.Join(path.Dir(current), directive.token)
				if filepath.IsAbs(directive.token) {
					written = relativeInProject(projectRoot, directive.token)
					if written == "" {
						written = relativeInProject(realRoot, directive.token)
					}
				}
				candidate := target
				if candidate == "" {
					candidate = written
				}
				if written == "" || written == ".." || strings.HasPrefix(written, "../") {
					written = candidate
				}
				from := IncludeEdge{From: current, To: written, Line: directive.line}
				for _, failure := range directoryFailures {
					if candidate == failure.path || strings.HasPrefix(candidate, failure.path+"/") {
						return nil, includeScanError("read project directory", failure, from)
					}
				}
				if errors.Is(normalizeErr, fs.ErrPermission) || errors.Is(normalizeErr, fs.ErrNotExist) {
					return nil, includeScanError("resolve include path", scanFailure{target, normalizeErr}, from)
				}
			}
			if normalizeErr != nil {
				code := CodeInvalidInclude
				if errors.Is(normalizeErr, errUnresolvedInclude) {
					code = CodeUnresolvedInclude
				}
				graph.addDiagnostic(Diagnostic{
					Code: code, Path: current, Line: directive.line,
					Message: normalizeErr.Error(), nodes: []string{current},
				})
				continue
			}
			edge := IncludeEdge{From: current, To: target, Line: directive.line}
			if first, duplicate := seenTargets[target]; duplicate {
				graph.addDiagnostic(Diagnostic{
					Code: CodeDuplicateInclude, Path: current, Line: directive.line,
					Message: fmt.Sprintf("include %q duplicates line %d", target, first.Line),
					nodes:   []string{current, target},
				})
				continue
			}
			seenTargets[target] = edge
			graph.Edges = append(graph.Edges, edge)
			graph.adjacent[current] = append(graph.adjacent[current], edge)
			targetFile, exists := files[target]
			if !exists || !targetFile.mode.IsRegular() {
				if exists || !pending[target] {
					graph.addDiagnostic(Diagnostic{
						Code: CodeUnresolvedInclude, Path: current, Line: directive.line,
						Message: fmt.Sprintf("include %q does not resolve to a regular file", target),
						nodes:   []string{current, target},
					})
				}
				continue
			}
			first, queued := incoming[target]
			if first.Line == 0 {
				incoming[target] = edge
			}
			if !queued {
				queue = append(queue, target)
				sort.Strings(queue)
			}
		}
	}
	if projectRoot != "" {
		if _, err := os.Stat(projectRoot); err != nil {
			return nil, realize.WrapProjectAccessError("inspect project root after instruction scanning", err)
		}
	}
	if len(directoryFailures) != 0 {
		return nil, includeScanError("read project directory", directoryFailures[0], IncludeEdge{})
	}
	if readFailure.err != nil {
		return nil, includeScanError("read instruction file", readFailure, incoming[readFailure.path])
	}
	sort.Slice(graph.Edges, func(left, right int) bool {
		if graph.Edges[left].From != graph.Edges[right].From {
			return graph.Edges[left].From < graph.Edges[right].From
		}
		if graph.Edges[left].To != graph.Edges[right].To {
			return graph.Edges[left].To < graph.Edges[right].To
		}
		return graph.Edges[left].Line < graph.Edges[right].Line
	})
	for source := range graph.adjacent {
		sort.Slice(graph.adjacent[source], func(left, right int) bool {
			if graph.adjacent[source][left].To != graph.adjacent[source][right].To {
				return graph.adjacent[source][left].To < graph.adjacent[source][right].To
			}
			return graph.adjacent[source][left].Line < graph.adjacent[source][right].Line
		})
	}
	graph.findCycles()
	graph.findMultiplePaths()
	graph.attachChains()
	graph.sortDiagnostics()
	return graph, nil
}

func includeScanError(operation string, failure scanFailure, from IncludeEdge) error {
	location := fmt.Sprintf("%s %s", operation, diagnostic.Token(failure.path))
	if from.Line != 0 {
		if from.To != failure.path {
			location = fmt.Sprintf("include %s: %s", diagnostic.Token(from.To), location)
		}
		location = fmt.Sprintf("%s:%d: %s", diagnostic.Escape(from.From), from.Line, location)
	}
	guidance := "check the named path and retry"
	switch {
	case errors.Is(failure.err, fs.ErrPermission):
		guidance = "grant the user running acr read permission and search (execute) permission on directories in the path, then retry"
	case errors.Is(failure.err, fs.ErrNotExist):
		if from.Line != 0 {
			guidance = "restore the missing path or correct or remove the import, then retry"
		} else {
			guidance = "restore the missing path or verify --project, then retry"
		}
	}
	return fmt.Errorf("%s: %w; %s", location, diagnostic.FilesystemCause(failure.err), guidance)
}

func tesslOwnedInstructionPath(filename string) bool {
	if filename == ".tessl" || strings.HasPrefix(filename, ".tessl/") {
		return true
	}
	for _, component := range strings.Split(filename, "/") {
		if strings.HasPrefix(component, "tessl__") {
			return true
		}
	}
	return false
}

func indexProjectFiles(projectRoot string) (map[string]projectFile, []string, error) {
	files := make(map[string]projectFile)
	var roots []string
	err := filepath.WalkDir(projectRoot, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if filename == projectRoot {
			return nil
		}
		relative, err := filepath.Rel(projectRoot, filename)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if entry.Type()&fs.ModeSymlink != 0 {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if relative == ".git" || strings.HasPrefix(relative, ".git/") || relative == ".agents" || strings.HasPrefix(relative, ".agents/") {
				return filepath.SkipDir
			}
			files[relative] = projectFile{mode: entry.Type()}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect project path %q: %w", relative, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		files[relative] = projectFile{mode: info.Mode()}
		base := path.Base(relative)
		if base == "CLAUDE.md" || base == "AGENTS.md" {
			roots = append(roots, relative)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk project root %q: %w", projectRoot, err)
	}
	sort.Strings(roots)
	return files, roots, nil
}

func indexSnapshotFiles(project adapter.Snapshot) (map[string]projectFile, []string, []scanFailure, error) {
	directories, ok := project.(adapter.DirectorySnapshot)
	if !ok {
		return nil, nil, nil, fmt.Errorf("discover instruction includes: project snapshot does not support directory reads")
	}
	files := make(map[string]projectFile)
	var roots []string
	var failures []scanFailure
	queue := []string{"."}
	for len(queue) != 0 {
		directory := queue[0]
		queue = queue[1:]
		entries, err := directories.ReadDir(directory)
		if err != nil {
			failure := scanFailure{directory, err}
			if directory == "." || (!errors.Is(err, fs.ErrPermission) && !errors.Is(err, fs.ErrNotExist)) {
				return nil, nil, nil, includeScanError("read project directory", failure, IncludeEdge{})
			}
			// Other directories can still expose the import that led here.
			// A partial index is never returned as a successful graph.
			failures = append(failures, failure)
			continue
		}
		sort.Slice(entries, func(left, right int) bool { return entries[left].Path < entries[right].Path })
		for _, entry := range entries {
			relative := strings.TrimPrefix(entry.Path, "./")
			if entry.Mode&fs.ModeSymlink != 0 {
				files[relative] = projectFile{mode: entry.Mode}
				continue
			}
			if entry.Mode.IsDir() {
				if relative != ".git" && !strings.HasPrefix(relative, ".git/") && relative != ".agents" && !strings.HasPrefix(relative, ".agents/") {
					files[relative] = projectFile{mode: entry.Mode}
					queue = append(queue, relative)
				}
				continue
			}
			if !entry.Mode.IsRegular() {
				continue
			}
			files[relative] = projectFile{mode: entry.Mode}
			base := path.Base(relative)
			if base == "CLAUDE.md" || base == "AGENTS.md" {
				roots = append(roots, relative)
			}
		}
		sort.Strings(queue)
	}
	sort.Strings(roots)
	return files, roots, failures, nil
}

type includeDirective struct {
	token string
	line  int
}

func scanIncludeDirectives(filename string, content []byte) ([]includeDirective, []Diagnostic) {
	lines := physicalLines(content)
	var directives []includeDirective
	var diagnostics []Diagnostic
	var fence byte
	var fenceWidth int
	managed := false
	projectBlock := false
	for index, raw := range lines {
		line := trimPhysicalEOL(raw)
		trimmed := bytes.TrimLeft(line, " \t")
		if managed {
			if endMarkerPattern.Match(line) {
				managed = false
				continue
			}
			if !projectBlock {
				continue
			}
		}
		if marker := beginMarkerPattern.FindSubmatch(line); marker != nil {
			projectBlock = string(marker[2]) == adapter.ProjectBlockSource && (string(marker[3]) == "project-instructions-import" || string(marker[3]) == "project-instructions")
			managed = true
			continue
		}
		if marker, width := fenceMarker(trimmed); marker != 0 {
			if fence == 0 {
				fence, fenceWidth = marker, width
			} else if fence == marker && width >= fenceWidth {
				fence, fenceWidth = 0, 0
			}
			continue
		}
		if fence != 0 || len(trimmed) == 0 || trimmed[0] != '@' {
			continue
		}
		fields := bytes.Fields(trimmed)
		if len(fields) == 0 || len(fields[0]) == 1 {
			continue
		}
		directives = append(directives, includeDirective{token: string(fields[0][1:]), line: index + 1})
	}
	if managed {
		diagnostics = append(diagnostics, Diagnostic{
			Code: CodeInvalidInclude, Path: filename,
			Message: "unterminated ACR block while scanning includes", nodes: []string{filename},
		})
	}
	return directives, diagnostics
}

func physicalLines(content []byte) [][]byte {
	if len(content) == 0 {
		return nil
	}
	var lines [][]byte
	for start := 0; start < len(content); {
		newline := bytes.IndexByte(content[start:], '\n')
		if newline < 0 {
			lines = append(lines, content[start:])
			break
		}
		end := start + newline + 1
		lines = append(lines, content[start:end])
		start = end
	}
	return lines
}

func trimPhysicalEOL(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte{'\n'})
	line = bytes.TrimSuffix(line, []byte{'\r'})
	return line
}

func fenceMarker(line []byte) (byte, int) {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return 0, 0
	}
	marker := line[0]
	width := 0
	for width < len(line) && line[width] == marker {
		width++
	}
	if width < 3 {
		return 0, 0
	}
	return marker, width
}

func relativeInProject(root, filename string) string {
	if root == "" {
		return ""
	}
	relative, err := filepath.Rel(root, filename)
	relative = filepath.ToSlash(relative)
	if err != nil || relative == ".." || strings.HasPrefix(relative, "../") {
		return ""
	}
	return relative
}

func hasIndexedCaseAlias(files map[string]projectFile, filename string) bool {
	for stored, file := range files {
		if file.mode.IsRegular() && strings.EqualFold(stored, filename) && realize.ValidateTargetPath(stored) == nil {
			return true
		}
	}
	return false
}

func normalizeIncludePath(realRoot, source, token string, files map[string]projectFile, rooted *adapter.RootSnapshot) (string, error) {
	if token == "" || strings.ContainsRune(token, '\x00') {
		return "", errors.New("include path is empty or contains NUL")
	}
	resolved := filepath.FromSlash(token)
	if !filepath.IsAbs(resolved) {
		// Join would erase symlink components before the filesystem resolves them.
		resolved = filepath.FromSlash(path.Dir(source)) + string(filepath.Separator) + resolved
		if realRoot != "" {
			resolved = realRoot + string(filepath.Separator) + resolved
		} else {
			// An opaque snapshot cannot resolve symlinks. Refuse them before ..
			// can erase a component, retaining the snapshot's no-follow contract.
			current := "."
			for _, component := range strings.Split(filepath.ToSlash(resolved), "/") {
				current = path.Join(current, component)
				if files[current].mode&fs.ModeSymlink != 0 {
					return "", errors.New("include path traverses a symlink without a filesystem project root")
				}
			}
		}
	}
	if filepath.IsAbs(resolved) {
		if realRoot == "" {
			return "", errors.New("absolute include path requires a filesystem project root")
		}
		realTarget, err := filepath.EvalSymlinks(resolved)
		// Keep the component reported after link expansion. The ancestor
		// walk can replace that error with one on the written path.
		var failedComponent string
		var refusal *fs.PathError
		if errors.As(err, &refusal) {
			failedComponent = relativeInProject(realRoot, refusal.Path)
			if failedComponent != "" {
				_, indexed := files[failedComponent]
				if errors.Is(err, fs.ErrPermission) || (indexed && errors.Is(err, fs.ErrNotExist)) {
					return failedComponent, diagnostic.FilesystemCause(err)
				}
			}
		}
		missingSuffix := ""
		if os.IsNotExist(err) {
			// A selected instruction host may not exist until realization creates it.
			// Resolve the deepest existing ancestor without cleaning away symlinks
			// before parent segments. Lstat keeps dangling symlinks from being
			// mistaken for missing hosts or directories.
			ancestor := resolved
			for {
				if _, statErr := os.Lstat(ancestor); !os.IsNotExist(statErr) {
					if statErr != nil {
						err = statErr
					} else {
						realTarget, err = filepath.EvalSymlinks(ancestor)
					}
					break
				}
				separator := strings.LastIndexAny(ancestor, string(filepath.Separator))
				missingSuffix = ancestor[separator+1:] + string(filepath.Separator) + missingSuffix
				ancestor = ancestor[:separator]
				if ancestor == "" {
					ancestor = string(filepath.Separator)
				}
			}
		}
		if err != nil {
			// EvalSymlinks reports the failing component after expanding links.
			// Use it only to locate a failed in-project directory, not as an edge.
			return failedComponent, errors.New("cannot resolve include path; check path components, symlinks, and access permissions")
		}
		resolved = relativeInProject(realRoot, realTarget)
		nativeRoot := realRoot
		if resolved == "" {
			// A case-only project prefix must name the same directory. Leaf
			// identity alone would not prove the target is inside the project.
			for ancestor := filepath.Dir(realTarget); ancestor != filepath.Dir(ancestor); ancestor = filepath.Dir(ancestor) {
				if !strings.EqualFold(ancestor, realRoot) {
					continue
				}
				rootInfo, rootErr := os.Stat(realRoot)
				ancestorInfo, ancestorErr := os.Stat(ancestor)
				if rootErr == nil && ancestorErr == nil && os.SameFile(rootInfo, ancestorInfo) {
					resolved = relativeInProject(ancestor, realTarget)
					nativeRoot = ancestor
				}
				break
			}
			if nativeRoot == realRoot {
				return "", errors.New("include path escapes the project")
			}
		}
		// A missing directory cannot be traversed, even if .. would cancel it.
		for _, component := range strings.Split(missingSuffix, string(filepath.Separator)) {
			if component == ".." {
				return "", fmt.Errorf("include %w", errUnresolvedInclude)
			}
		}
		if _, indexed := files[resolved]; rooted != nil && missingSuffix == "" && (nativeRoot != realRoot || !indexed) && hasIndexedCaseAlias(files, resolved) {
			stored, err := rooted.MatchInstructionSpelling(nativeRoot, resolved)
			if err != nil {
				return "", fmt.Errorf("include %q has no proven on-disk spelling: %v", token, diagnostic.FilesystemCause(err))
			}
			if !files[stored].mode.IsRegular() {
				return "", fmt.Errorf("include %q %w", token, errUnresolvedInclude)
			}
			relative, err := filepath.Rel(filepath.FromSlash(path.Dir(source)), filepath.FromSlash(stored))
			if err != nil {
				return "", fmt.Errorf("include %q cannot be expressed relative to the importing file; check its on-disk spelling", token)
			}
			if !utf8.ValidString(relative) || strings.ContainsFunc(relative, func(r rune) bool {
				return unicode.IsSpace(r) || !unicode.IsPrint(r)
			}) {
				spelling := stored
				if filepath.IsAbs(token) {
					spelling = filepath.Join(realRoot, filepath.FromSlash(stored))
				}
				return "", fmt.Errorf("include %q uses a case-only alias for %q; rename or move the target so its path relative to the importing file is a single printable UTF-8 token, then use its exact spelling", token, spelling)
			}
			return stored, nil
		}
		if nativeRoot != realRoot {
			return "", fmt.Errorf("include %q does not use the project root spelling %q; use an exact project-relative path from the importing file", token, realRoot)
		}
		resolved = filepath.Join(resolved, missingSuffix)
	}
	resolved = filepath.ToSlash(filepath.Clean(resolved))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return "", errors.New("include path escapes the project")
	}
	return resolved, nil
}

func (graph *IncludeGraph) addDiagnostic(diagnostic Diagnostic) {
	diagnostic.Chain = append([]string(nil), diagnostic.Chain...)
	diagnostic.nodes = append([]string(nil), diagnostic.nodes...)
	graph.Diagnostics = append(graph.Diagnostics, diagnostic)
}

func (graph *IncludeGraph) findCycles() {
	state := make(map[string]uint8)
	var stack []string
	var visit func(string)
	visit = func(node string) {
		state[node] = 1
		stack = append(stack, node)
		for _, edge := range graph.adjacent[node] {
			switch state[edge.To] {
			case 0:
				visit(edge.To)
			case 1:
				start := 0
				for start < len(stack) && stack[start] != edge.To {
					start++
				}
				cycle := append([]string(nil), stack[start:]...)
				cycle = append(cycle, edge.To)
				graph.addDiagnostic(Diagnostic{
					Code: CodeIncludeCycle, Path: edge.From, Line: edge.Line,
					Message: "include cycle: " + strings.Join(cycle, " -> "),
					Chain:   cycle, nodes: cycle,
				})
			}
		}
		stack = stack[:len(stack)-1]
		state[node] = 2
	}
	for _, root := range graph.Roots {
		if state[root] == 0 {
			visit(root)
		}
	}
}

func (graph *IncludeGraph) findMultiplePaths() {
	for _, root := range graph.Roots {
		counts := map[string]int{root: 1}
		var walk func(string, map[string]bool)
		walk = func(node string, active map[string]bool) {
			if active[node] {
				return
			}
			nextActive := make(map[string]bool, len(active)+1)
			for key, value := range active {
				nextActive[key] = value
			}
			nextActive[node] = true
			for _, edge := range graph.adjacent[node] {
				counts[edge.To]++
				if counts[edge.To] <= 2 {
					walk(edge.To, nextActive)
				}
			}
		}
		walk(root, nil)
		var duplicates []string
		for node, count := range counts {
			if node != root && count > 1 {
				duplicates = append(duplicates, node)
			}
		}
		sort.Strings(duplicates)
		for _, node := range duplicates {
			chain := graph.shortestPath(root, node)
			graph.addDiagnostic(Diagnostic{
				Code: CodeDuplicateInclude, Path: root,
				Message: fmt.Sprintf("destination %q is reachable by more than one include path", node),
				Chain:   chain, nodes: append([]string{root}, node),
			})
		}
	}
}

func (graph *IncludeGraph) attachChains() {
	for index := range graph.Diagnostics {
		diagnostic := &graph.Diagnostics[index]
		if len(diagnostic.Chain) != 0 {
			continue
		}
		best := []string(nil)
		for _, root := range graph.Roots {
			chain := graph.shortestPath(root, diagnostic.Path)
			if len(chain) == 0 {
				continue
			}
			if len(best) == 0 || len(chain) < len(best) || (len(chain) == len(best) && strings.Join(chain, "\x00") < strings.Join(best, "\x00")) {
				best = chain
			}
		}
		if len(best) == 0 {
			best = []string{diagnostic.Path}
		}
		for _, node := range diagnostic.nodes {
			if len(best) == 0 || best[len(best)-1] != node {
				best = append(best, node)
			}
		}
		diagnostic.Chain = best
	}
}

func (graph *IncludeGraph) sortDiagnostics() {
	sort.Slice(graph.Diagnostics, func(left, right int) bool {
		if graph.Diagnostics[left].Code != graph.Diagnostics[right].Code {
			return graph.Diagnostics[left].Code < graph.Diagnostics[right].Code
		}
		if graph.Diagnostics[left].Path != graph.Diagnostics[right].Path {
			return graph.Diagnostics[left].Path < graph.Diagnostics[right].Path
		}
		if graph.Diagnostics[left].Line != graph.Diagnostics[right].Line {
			return graph.Diagnostics[left].Line < graph.Diagnostics[right].Line
		}
		return graph.Diagnostics[left].Message < graph.Diagnostics[right].Message
	})
}

func (graph *IncludeGraph) shortestPath(root, leaf string) []string {
	if root == leaf {
		return []string{root}
	}
	type route struct{ nodes []string }
	queue := []route{{nodes: []string{root}}}
	seen := map[string]bool{root: true}
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		node := current.nodes[len(current.nodes)-1]
		for _, edge := range graph.adjacent[node] {
			if seen[edge.To] {
				continue
			}
			next := append(append([]string(nil), current.nodes...), edge.To)
			if edge.To == leaf {
				return next
			}
			seen[edge.To] = true
			queue = append(queue, route{nodes: next})
		}
	}
	return nil
}

// Reachable reports whether leaf is root or is transitively included by root.
func (graph *IncludeGraph) Reachable(root, leaf string) bool {
	return len(graph.shortestPath(root, leaf)) != 0
}

// ValidateSelected fails when any selected root belongs to a connected
// component carrying a graph diagnostic. Findings in untouched components
// remain available as warnings through Diagnostics.
func (graph *IncludeGraph) ValidateSelected(selectedRoots []string) error {
	selected := make(map[string]bool, len(selectedRoots))
	for _, root := range selectedRoots {
		selected[root] = true
	}
	var affected []Diagnostic
	for _, diagnostic := range graph.Diagnostics {
		for root := range selected {
			if graph.sameComponent(root, diagnostic.nodes) {
				affected = append(affected, diagnostic)
				break
			}
		}
	}
	if len(affected) == 0 {
		return nil
	}
	return &GraphError{Diagnostics: affected}
}

func (graph *IncludeGraph) sameComponent(root string, nodes []string) bool {
	if len(nodes) == 0 {
		return false
	}
	undirected := make(map[string][]string)
	for _, edge := range graph.Edges {
		undirected[edge.From] = append(undirected[edge.From], edge.To)
		undirected[edge.To] = append(undirected[edge.To], edge.From)
	}
	wanted := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		wanted[node] = true
	}
	queue := []string{root}
	seen := map[string]bool{root: true}
	for len(queue) != 0 {
		node := queue[0]
		queue = queue[1:]
		if wanted[node] {
			return true
		}
		for _, next := range undirected[node] {
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

// DeepestSharedHost returns the deepest existing node reachable from every
// selected root. Ties use lexical path order.
func (graph *IncludeGraph) DeepestSharedHost(selectedRoots []string) (string, bool) {
	if len(selectedRoots) == 0 {
		return "", false
	}
	candidates := make(map[string]int)
	for _, root := range selectedRoots {
		queue := []string{root}
		depth := map[string]int{root: 0}
		for len(queue) != 0 {
			node := queue[0]
			queue = queue[1:]
			for _, edge := range graph.adjacent[node] {
				if _, exists := depth[edge.To]; exists {
					continue
				}
				depth[edge.To] = depth[node] + 1
				queue = append(queue, edge.To)
			}
		}
		if root == selectedRoots[0] {
			for node, nodeDepth := range depth {
				candidates[node] = nodeDepth
			}
			continue
		}
		for node := range candidates {
			nodeDepth, exists := depth[node]
			if !exists {
				delete(candidates, node)
				continue
			}
			if nodeDepth < candidates[node] {
				candidates[node] = nodeDepth
			}
		}
	}
	hostable := make(map[string]int, len(candidates))
	descendants := make(map[string]map[string]bool, len(candidates))
	for candidate, depth := range candidates {
		if !graph.excludedHosts[candidate] {
			hostable[candidate] = depth
			descendants[candidate] = graph.descendants(candidate)
		}
	}
	best := ""
	bestDepth := -1
	for candidate, depth := range hostable {
		if !onOneIncludeChain(candidate, hostable, descendants) {
			continue
		}
		if depth > bestDepth || (depth == bestDepth && (best == "" || candidate < best)) {
			best, bestDepth = candidate, depth
		}
	}
	return best, best != ""
}

// onOneIncludeChain reports whether every other hostable candidate includes
// host or is included by it. A file importing several hostable Markdown files
// fans out: none of its imports reaches the others, so each sibling fails here
// and the importing file stays the deepest host instead of the alphabetically
// first sibling. Excluded Tessl-owned files never host, so they are not
// siblings either.
func onOneIncludeChain(host string, candidates map[string]int, descendants map[string]map[string]bool) bool {
	for other := range candidates {
		if other != host && !descendants[host][other] && !descendants[other][host] {
			return false
		}
	}
	return true
}

func (graph *IncludeGraph) descendants(node string) map[string]bool {
	reached := make(map[string]bool)
	queue := []string{node}
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		for _, edge := range graph.adjacent[current] {
			if !reached[edge.To] {
				reached[edge.To] = true
				queue = append(queue, edge.To)
			}
		}
	}
	return reached
}
