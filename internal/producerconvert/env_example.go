package producerconvert

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"go.yaml.in/yaml/v4"
)

const (
	envExample               = ".env.example"
	tesslToken               = "TESSL_TOKEN"
	publisherTokenExpression = "${{ secrets." + tesslToken + " }}"
)

// These facts are minted by the exact publisher translators. Planning adds
// the workflow path only after accepting and recording the replacement.
type publisherBinding struct{ workflow, job, field string }

var (
	tokenName = regexp.MustCompile(`(?i)\b` + tesslToken + `\b`)
	// Other entries are admitted only if they can be bounded to one physical
	// line. A multiline value or continuation could enclose the apparent assignment.
	exampleEntry = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?[A-Za-z_][A-Za-z0-9_]*[ \t]*=[ \t]*(?:"(?:[^"\\\r\n]|\\[^\r\n])*"|'[^'\r\n]*'|[^"'\\\r\n]*?)(?:[ \t]+#[^\r\n]*)?[ \t]*$`)
)

func exampleRemoval(data []byte) (span sourceSpan, line int, reason string) {
	if !proofText(data) {
		return span, 0, "expected a UTF-8 text example"
	}
	offset := 0
	for raw := range bytes.SplitAfterSeq(data, []byte("\n")) {
		start := offset
		offset += len(raw)
		body := string(raw)
		if trimmed, ok := strings.CutSuffix(body, "\n"); ok {
			body = strings.TrimSuffix(trimmed, "\r")
		}
		if body == tesslToken+"=" || body == tesslToken+"=REPLACE_ME" {
			if span.end != 0 {
				return sourceSpan{}, sourceLine(data, start), "duplicate TESSL_TOKEN assignment"
			}
			span = sourceSpan{start, offset}
			continue
		}
		trimmed := strings.TrimLeft(body, " \t")
		if !strings.ContainsRune(body, '\r') && !strings.HasSuffix(strings.TrimRight(body, " \t"), `\`) &&
			(trimmed == "" || strings.HasPrefix(trimmed, "#") || exampleEntry.MatchString(body)) {
			continue
		}
		return sourceSpan{}, sourceLine(data, start), "cannot isolate a single-line placeholder in ambiguous example syntax"
	}
	if span.end == 0 {
		if loc := tokenName.FindIndex(data); loc != nil {
			line = sourceLine(data, loc[0])
		}
		return span, line, "TESSL_TOKEN is not a canonical placeholder assignment"
	}
	return span, sourceLine(data, span.start), ""
}

func blockExample(p *Plan, name string, line int, reason string) {
	var lines []int
	if line > 0 {
		lines = []int{line}
	}
	p.recordBlocker(Blocker{Path: name, Lines: lines, Reason: reason,
		Remedy: "Resolve the reported TESSL_TOKEN dependency or retire the obsolete example assignment manually, then rerun with --dry-run."})
}

// Minted by the accepted changelog rewrite, for one exact planned file.
type exampleHistoricalChangelog struct {
	path, digest string
	wrappers     []sourceSpan
}

func (h exampleHistoricalChangelog) use(name string, state fileState, replacedPublisher, published bool) (int, string) {
	line, reason := exampleUse(name, state, replacedPublisher)
	if reason != tokenSurvives || name != h.path || published || state.Mode&0o111 != 0 ||
		len(h.wrappers) == 0 || digest(state.Content) != h.digest {
		return line, reason
	}
	// Reviewed historical text is not evidence of a live reference. Check
	// every other byte, but never count this scan as proof of safe removal.
	live := bytes.Clone(state.Content)
	for _, span := range h.wrappers {
		mask(live[span.start:span.end])
	}
	if loc := tokenName.FindIndex(live); loc != nil {
		return sourceLine(live, loc[0]), tokenSurvives
	}
	return line, "reviewed historical changelog archive is outside the supported placeholder retirement formats"
}

func (p *Plan) retireExample(root *os.Root, check func([]byte) (int, bool), published map[string]bool, bindings []publisherBinding, historical exampleHistoricalChangelog, readIndex func(*os.Root) ([]byte, error)) {
	state := p.before[envExample]
	if state.Link != "" || state.Directory || state.Mode&0o111 != 0 || published[envExample] {
		blockExample(p, envExample, 0, "placeholder retirement requires a non-executable regular example outside the published inventory")
		return
	}
	retain := func(name string, line int, reason string) {
		if line > 0 {
			name = fmt.Sprintf("%s:%d", name, line)
		}
		p.Report.Notes = append(p.Report.Notes, fmt.Sprintf("Retain the TESSL_TOKEN example in .env.example unchanged. Removal was not proven (%s): %s.", name, reason))
	}
	span, line, shapeReason := exampleRemoval(state.Content)
	checked := bytes.Clone(state.Content)
	if shapeReason == "" {
		mask(checked[span.start:span.end])
	}
	// A bare mention is neither a placeholder assignment nor proof of use.
	// Mask only the name in comments and on a line containing just the name.
	// Keep other content visible to the existing source checks.
	for raw := range bytes.SplitSeq(checked, []byte("\n")) {
		trimmed := bytes.TrimSpace(raw)
		if bytes.HasPrefix(trimmed, []byte("#")) || strings.EqualFold(string(trimmed), tesslToken) {
			for _, loc := range tokenName.FindAllIndex(raw, -1) {
				mask(raw[loc[0]:loc[1]])
			}
		}
	}
	if loc := tokenName.FindIndex(checked); loc != nil {
		reason := tokenSurvives
		if shapeReason != "" {
			reason = shapeReason + "; " + reason
		}
		blockExample(p, envExample, sourceLine(checked, loc[0]), reason)
		return
	}
	if at, ok := check(checked); !ok {
		blockExample(p, envExample, at, "unrelated example entries require manual migration to preserve their bytes")
		return
	}
	modeProven := preservableExampleMode(root, state.Mode)
	index, err := readIndex(root)
	var entries map[string]bool
	var excludedInput bool
	var indexPath, indexReason string
	if err != nil {
		indexPath, indexReason = envExample, "cannot verify the Git index for placeholder retirement"
		if errors.Is(err, errExampleIndexOverride) {
			indexReason += "; " + errExampleIndexOverride.Error()
		}
	} else {
		entries, excludedInput, indexPath, indexReason = p.exampleTrackedInputs(index, published)
	}
	if entries == nil {
		entries = map[string]bool{}
	}
	trackedPublishers := make(map[string]bool, len(bindings))
	for _, binding := range bindings {
		if entries[binding.workflow] && binding.job != "" && binding.field != "" {
			trackedPublishers[binding.workflow] = true
		}
	}
	for _, change := range p.changes {
		if change.Operation != "remove" {
			entries[change.Path] = true
		}
	}
	var proofPath, proofReason string
	var proofLine int
	for _, name := range sortedPaths(p.after) {
		state := p.after[name]
		// Look for known references in the admitted snapshot, even without
		// index evidence. Only tracked or planned inputs can affect proof.
		if name == envExample || state.Digest == "" || state.Directory || state.Link != "" ||
			snapshotExclusion(name) != "" || consumerFile(name) {
			continue
		}
		if line, reason := historical.use(name, state, trackedPublishers[name], published[name]); reason != "" {
			survives := reason == tokenSurvives
			// Report an original line only for unchanged files. A planned edit
			// may have moved or introduced the occurrence.
			if p.before[name].Digest != state.Digest && line > 0 {
				reason = fmt.Sprintf("planned line %d: %s", line, reason)
				line = 0
			}
			if survives {
				blockExample(p, name, line, reason)
			} else if entries[name] && proofReason == "" {
				proofPath, proofLine, proofReason = name, line, reason
			}
		}
	}
	if len(p.Report.Blockers) != 0 {
		return
	}
	switch {
	case !modeProven:
		retain(envExample, 0, "the example has a special, unavailable, or changed file mode that cannot be preserved")
		return
	case indexReason != "":
		retain(indexPath, 0, indexReason)
		return
	case shapeReason != "":
		retain(envExample, line, shapeReason)
		return
	case !entries[envExample]:
		retain(envExample, line, "placeholder retirement requires a tracked .env.example")
		return
	case len(bindings) == 0:
		retain(envExample, line, "no accepted publisher replacement removed an explicit TESSL_TOKEN binding")
		return
	case len(trackedPublishers) == 0:
		retain(envExample, line, "the removed TESSL_TOKEN binding must belong to a tracked publisher")
		return
	case excludedInput:
		retain(envExample, line, "a tracked path is excluded from inspection")
		return
	case proofReason != "":
		retain(proofPath, proofLine, proofReason)
		return
	}
	// Mask the assignment while checking so any diagnostic uses source line
	// numbers. The planned edit later removes only that line's original bytes.
	remainder := bytes.Clone(state.Content)
	mask(remainder[span.start:span.end])
	if line, reason := exampleTextUse(remainder); reason != "" {
		retain(envExample, line, reason)
		return
	} else if line, reason := exampleLiteralEntries(remainder); reason != "" {
		retain(envExample, line, reason)
		return
	}
	p.exampleIndexDigest = digest(index)
	p.change(envExample, append(remainder[:span.start], remainder[span.end:]...), state.Mode)
	p.Report.Notes = append(p.Report.Notes, "Remove the obsolete TESSL_TOKEN publisher placeholder from .env.example.")
}

var errExampleIndexOverride = errors.New("unset GIT_INDEX_FILE and GIT_COMMON_DIR before retrying placeholder retirement")

// Use the selected checkout's stage-zero index, never objects, untracked
// discovery, or a query that stats tracked worktree paths. The existing Git
// runner bounds output and disables fsmonitor and lazy fetching.
func exampleIndex(root *os.Root) ([]byte, error) {
	env := os.Environ()
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key == "GIT_INDEX_FILE" || key == "GIT_COMMON_DIR" {
			return nil, errExampleIndexOverride
		}
	}
	if info, err := gitIgnoreMetadata(root); err != nil || info == nil {
		return nil, fmt.Errorf("selected checkout has missing or unusable Git metadata")
	}
	return runGitIgnoreQueryWithEnv(root, env, "ls-files", "--cached", "--stage", "-v", "-z", "--")
}

func (p *Plan) exampleTrackedInputs(index []byte, published map[string]bool) (map[string]bool, bool, string, string) {
	const unusable = "cannot match the Git index to the admitted checkout inputs for placeholder retirement"
	if len(index) == 0 || index[len(index)-1] != 0 {
		return nil, false, envExample, unusable
	}
	entries := map[string]bool{}
	excludedInput := false
	var firstPath, firstReason string
	for record := range bytes.SplitSeq(index[:len(index)-1], []byte{0}) {
		meta, name, ok := strings.Cut(string(record), "\t")
		if !ok || !utf8.ValidString(name) || !fs.ValidPath(name) || name == "." || strings.ContainsFunc(name, unicode.IsControl) {
			return nil, false, envExample, unusable
		}
		fields := strings.Fields(meta)
		_, seen := entries[name]
		if len(fields) != 4 || seen || fields[0] != "H" && fields[0] != "h" || fields[3] != "0" {
			return nil, false, name, unusable
		}
		excluded := snapshotExclusion(name) != "" || !relevantPath(".", name)
		if excluded || consumerFile(name) {
			if !excluded || published[name] {
				return nil, false, name, "protected tracked path prevents proving that no TESSL_TOKEN use survives"
			}
			// Track the index entry for duplicate detection, but do not admit
			// its bytes or stop checking the other entries.
			entries[name] = false
			excludedInput = true
			continue
		}
		state := p.before[name]
		mode := "100644"
		if state.Mode&0o111 != 0 {
			mode = "100755"
		}
		if state.Digest == "" || state.Link != "" || state.Directory ||
			fields[1] != mode || !indexBlobMatches(fields[2], state.Content) {
			if firstReason == "" {
				firstPath, firstReason = name, "tracked bytes are missing, uninspectable, or differ from the admitted checkout input"
			}
		}
		entries[name] = state.Digest != "" && state.Link == "" && !state.Directory
	}
	return entries, excludedInput, firstPath, firstReason
}

// Object IDs detect staged bytes not represented by the working snapshot.
// These are Git's blob identities, not the transaction's SHA-256 fingerprints.
func indexBlobMatches(oid string, data []byte) bool {
	header := fmt.Sprintf("blob %d\x00", len(data))
	switch len(oid) {
	case sha1.Size * 2:
		h := sha1.New()
		h.Write([]byte(header))
		h.Write(data)
		return hex.EncodeToString(h.Sum(nil)) == oid
	case sha256.Size * 2:
		h := sha256.New()
		h.Write([]byte(header))
		h.Write(data)
		return hex.EncodeToString(h.Sum(nil)) == oid
	}
	return false
}

func (p Plan) verifyExampleIndex(root *os.Root) error {
	if p.exampleIndexDigest != "" {
		if !preservableExampleMode(root, p.before[envExample].Mode) {
			return refuse("source_changed", envExample, "example file mode changed since planning", "rerun the dry-run")
		}
		index, err := exampleIndex(root)
		if errors.Is(err, errExampleIndexOverride) {
			return refuse("source_changed", envExample, "Git index evidence is unavailable; "+errExampleIndexOverride.Error())
		}
		if err != nil || digest(index) != p.exampleIndexDigest {
			return refuse("source_changed", envExample, "Git index evidence for placeholder retirement changed or is unavailable", "rerun the dry-run")
		}
	}
	return nil
}

func preservableExampleMode(root *os.Root, mode uint32) bool {
	info, err := root.Lstat(envExample)
	return err == nil && info.Mode().IsRegular() && receiptMode(info.Mode()) == mode
}

func proofText(data []byte) bool {
	return utf8.Valid(data) && !bytes.ContainsFunc(data, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r'
	})
}

const (
	tokenSurvives = "a TESSL_TOKEN reference survives the publisher replacement"
	tokenUnknown  = "dynamic environment or secret access prevents proving that no TESSL_TOKEN use survives"
	inputUnknown  = "input is outside the supported placeholder retirement formats; TESSL_TOKEN use is indeterminate"
)

// These patterns can explain a refusal. A non-match does not admit an input.
var opaqueEnvAccess = regexp.MustCompile(`(?im)\b(?:getenvs?|lookupenv|environ|environb|getenvironmentvariables?|printenv|ENVIRON|variables_order)\b|` +
	`\b(?:process|Deno|Bun|import\.meta|os)\s*(?:\.\s*env\b|\[)|\b(?:env|secrets|vars)\s*[\[{]|\$\{\s*(?:!|\(P\))|\$env:|\$_(?:env|server)\b|%ENV\b|` +
	`\b(?:declare|typeset|local)\s+-[a-z]*n\b|\bcompgen\s+-[a-z]*[av]\b|\b(?:set|export|declare|typeset)\s+-[a-z]*p\b|\b(?:get-item|get-childitem|dir)\s+env:|` +
	`(?:^|[;&|({\x60:]|\b(?:builtin|command|exec))[ \t]*(?:(?:/usr)?/bin/)?(?:eval(?:[ \t]|$)|(?:env|set|export)(?:[ \t]*(?:$|[;&|<>)]|\$)|[ \t]+-[a-z]*0\b))|\beval\s*\(|` +
	`\bTESSL_["'\x60]|["'\x60]_?TOKEN\b`)

func exampleUse(name string, state fileState, replacedPublisher bool) (int, string) {
	data := state.Content
	if !proofText(data) {
		return 0, "tracked or planned bytes are not inspectable UTF-8 text for placeholder retirement"
	}
	if loc := tokenName.FindIndex(data); loc != nil {
		return sourceLine(data, loc[0]), tokenSurvives
	}
	ext := strings.ToLower(path.Ext(name))
	workflow := workflowYAML(name)
	documents, publisherOnly := 0, false
	var structuredLine int
	var structuredReason string
	switch ext {
	case ".yaml", ".yml", ".json":
		dec := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var doc yaml.Node
			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil || workflow && closedYAML(&doc) != nil {
				return 0, "structured input cannot be inspected for TESSL_TOKEN use"
			}
			if line, reason := exampleStructuredUse(&doc, workflow); reason == tokenSurvives {
				return line, reason
			} else if structuredReason == "" && reason != "" {
				structuredLine, structuredReason = line, reason
			}
			documents++
			if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
				top := doc.Content[0]
				publisherOnly = workflow && replacedPublisher && examplePublisherOnly(top)
				if name == manifest.Filename {
					artifacts := member(top, "artifacts")
					for _, key := range []string{"hooks", "scripts"} {
						if entry := member(artifacts, key); entry != nil {
							return entry.Line, inputUnknown
						}
					}
				}
			}
		}
	}
	if structuredReason != "" {
		return structuredLine, structuredReason
	}
	if line, reason := exampleTextUse(data); reason != "" {
		return line, reason
	}
	if state.Mode&0o111 != 0 {
		return 0, inputUnknown
	}
	// Only known declarative output and inert checkout text support a negative
	// conclusion. In particular, UTF-8, an extension, and a clean scan cannot
	// exclude computed lookups in arbitrary code, templates, or configuration.
	switch {
	case name == ".gitignore", name == manifest.Filename && documents == 1,
		name == publishWorkflowPath && string(data) == publishWorkflow,
		publisherOnly && documents == 1:
		return 0, ""
	case ext == ".md" && !strings.HasPrefix(name, ".github/"):
		return exampleProse(data)
	default:
		return 1, inputUnknown
	}
}

// No sibling jobs or script inputs: the recognized call is the only runtime
// entrypoint supported by this proof. The translator already checked its trigger.
func examplePublisherOnly(top *yaml.Node) bool {
	if !keysOnly(top, "name", "on", "permissions", "jobs") {
		return false
	}
	jobs := member(top, "jobs")
	if jobs == nil || jobs.Kind != yaml.MappingNode || len(jobs.Content) != 2 {
		return false
	}
	job := jobs.Content[1]
	with := member(job, "with")
	return keysOnly(job, "name", "uses", "with", "permissions") &&
		scalar(job, "uses") == branchPublisher+"@"+fleetPublisherPin &&
		keysOnly(with, "stamp-changelog", "acr-version") && scalar(with, "acr-version") == fleetPublisherPin
}

var (
	literalExampleEntry = regexp.MustCompile(`^(?:export[ \t]+)?[A-Za-z_][A-Za-z0-9_]*[ \t]*=[ \t]*(?:[A-Za-z0-9_.:/@+-]*|"[A-Za-z0-9_ .:/@+-]*"|'[A-Za-z0-9_ .:/@+-]*')(?:[ \t]+#[^\r\n]*)?$`)
	plainProseLine      = regexp.MustCompile(`^(?:#{1,6} )?[\pL\pN][\pL\pN .,_'!?\-]*$`)
)

func exampleLiteralEntries(data []byte) (int, string) {
	for i, raw := range bytes.Split(data, []byte("\n")) {
		line := strings.TrimSpace(string(raw))
		if line != "" && !strings.HasPrefix(line, "#") && !literalExampleEntry.MatchString(line) {
			return i + 1, inputUnknown
		}
	}
	return 0, ""
}

// Admit plain paragraphs and headings, optionally with the unconditional rule
// header. Markdown with code, markup, or other frontmatter stays indeterminate.
func exampleProse(data []byte) (int, string) {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	start := 0
	if len(lines) >= 3 && lines[0] == "---" && lines[1] == "alwaysApply: true" && lines[2] == "---" {
		start = 3
	}
	for i := start; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], " \t")
		if line != "" && !plainProseLine.MatchString(line) {
			return i + 1, inputUnknown
		}
	}
	return 0, ""
}

func exampleTextUse(data []byte) (int, string) {
	if loc := tokenName.FindIndex(data); loc != nil {
		return sourceLine(data, loc[0]), tokenSurvives
	}
	if loc := opaqueEnvAccess.FindIndex(data); loc != nil {
		return sourceLine(data, loc[0]), tokenUnknown
	}
	if start := bytes.Index(data, []byte("${{")); start >= 0 {
		expressions, complete := workflowExpressions(string(data))
		if !complete {
			return sourceLine(data, start), tokenUnknown
		}
		for _, expression := range expressions {
			complete := []byte("${{" + expression + "}}")
			start += bytes.Index(data[start:], complete)
			if tokenExpressionUse(expression) {
				return sourceLine(data, start), tokenUnknown
			}
			start += len(complete)
		}
	}
	return 0, ""
}

func exampleStructuredUse(node *yaml.Node, workflow bool) (int, string) {
	if node.Style&yaml.TaggedStyle != 0 && (node.Tag == "!!binary" || !strings.HasPrefix(node.Tag, "!!")) {
		return node.Line, "tagged input cannot be inspected for TESSL_TOKEN use"
	}
	if node.Kind == yaml.ScalarNode {
		if _, reason := exampleTextUse([]byte(node.Value)); reason != "" {
			return node.Line, reason
		}
		if workflow && strings.Contains(node.Value, "${{") {
			return node.Line, inputUnknown
		}
	}
	var firstLine int
	var firstReason string
	for _, child := range node.Content {
		if line, reason := exampleStructuredUse(child, workflow); reason == tokenSurvives {
			return line, reason
		} else if firstReason == "" && reason != "" {
			firstLine, firstReason = line, reason
		}
	}
	return firstLine, firstReason
}
