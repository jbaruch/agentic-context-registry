package producerconvert

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Shell continuations are recognized for refusal only. Keep the original
// source offsets and never run or rewrite a wrapped executable.
const (
	shellGap    = `(?:[ \t]|\\\r?\n)`
	wordEnd     = `[\s;&|()<>\x60]|$`
	shellWord   = `(?:[^\s;&|()<>\x60"']|"[^"\r\n]*"|'[^'\r\n]*')+`
	assignment  = `[A-Za-z_][A-Za-z0-9_]*=`
	assignments = `(?:` + assignment + `(?:` + shellWord + `)?` + shellGap + `+)*`
	pathPrefix  = `(?:[^\s;&|()<>\x60"'=]*/)?`
	shellFlags  = `(?:--?[^\s;&|()<>]+` + shellGap + `+)*`
	shellStart  = `(?:^|[;&|()\x60]|\b(?:then|do|if)` + shellGap + `+)` + shellGap + `*`
)

var (
	// Mixed prose, code and configuration still use conservative text checks.
	// Shell sources have their own command-position scan.
	textCommandPosition = regexp.MustCompile(`(?m)(?:` + shellStart + `(?:!` + shellGap + `+)?` +
		`(?:env` + shellGap + `+` + shellFlags + `-u` + shellGap + `+` + shellWord + shellGap + `+` + shellFlags + `)?` +
		`|\b(?:exec|command|env|sudo)` + shellGap + `+` + shellFlags + `)` + shellGap + `*` + assignments + pathPrefix +
		`(tessl)(?:[\s;&|()<>]|$|\\\r?\n)|"(?:[^"\r\n]*/)?(tessl)"|'(?:[^'\r\n]*/)?(tessl)'`)
	knownCommand  = regexp.MustCompile(`(?i)\b(tessl)\s+(?:--?[^\s]+\s+)*(?:install|uninstall|update|publish|review|login|plugin|lint|init|tile|build)(?:` + wordEnd + `)`)
	otherCommand  = regexp.MustCompile(`(?i)\b(tessl)[ \t]+(?:skill[ \t]+(?:lint|publish)|config[ \t]+(?:get|set|list|add|remove)|eval[ \t]+(?:run|lint))(?:` + wordEnd + `)|["'](tessl)[ \t]+`)
	commandPrefix = regexp.MustCompile(`(?i)^tessl["']?[ \t]+(?:--?[^\s]+[ \t]+)*`)
	continuations = strings.NewReplacer("\\\r\n", "", "\\\n", "")
)

// Refusals recognize literal operation syntax, never infer arbitrary behavior.
var statePatterns = []struct {
	pattern *regexp.Regexp
	reason  string
}{
	{regexp.MustCompile(`(?i)(?:tessl(?:-lock|-package)?\.json|\.tessl-plugin/plugin\.json)`), "Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"},
	{regexp.MustCompile(`\bTESSL_[A-Z0-9_]+\b`), "Tessl environment access has no established ACR variable or path binding"},
	{regexp.MustCompile(`\.tessl/(?:RULES\.md|tiles/|config|cache|plugins/\$)`), "Tessl state or installed path has no established ACR location or materialization contract"},
}

// Runtime/support files can construct a metadata path from separate components,
// using either platform's separators. Recognize the explicit directory component
// without interpreting the program. Markdown instructions receive the same check
// on the code a reader copies and runs; their prose and legal notices keep the
// literal-operation checks above.
var retiredMetadataDirectory = regexp.MustCompile(`(?i)\.tessl-plugin`)

func metadataOffsets(data []byte) []int {
	var offsets []int
	nameByte := func(b byte) bool {
		return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_' || b == '.' || b == '-'
	}
	for _, match := range retiredMetadataDirectory.FindAllIndex(data, -1) {
		start, end := match[0], match[1]
		if (start == 0 || !nameByte(data[start-1])) && (end == len(data) || !nameByte(data[end])) {
			offsets = append(offsets, start)
		}
	}
	return offsets
}

func runtimeSemanticOperation(data []byte) bool {
	data = publicRepositoryURLs.ReplaceAll(data, nil)
	if textCommandPosition.Match(data) || knownCommand.Match(data) || len(metadataOffsets(data)) != 0 {
		return true
	}
	for _, rule := range statePatterns {
		if rule.pattern.Match(data) {
			return true
		}
	}
	return false
}

func commandReason(tail []byte) string {
	// Stop at the end of this logical line, not a later source command.
	end, continued := 0, false
	for line := range bytes.SplitSeq(tail, []byte("\n")) {
		end += len(line)
		if end == len(tail) || !bytes.HasSuffix(bytes.TrimSuffix(line, []byte("\r")), []byte("\\")) {
			break
		}
		end++
		continued = true
	}
	if end < len(tail) && end > 0 && tail[end-1] == '\r' {
		end-- // the CR of a physical CRLF in this diagnostic view
	}
	tail = tail[:end]
	if continued {
		tail = []byte(continuations.Replace(string(tail)))
	}
	prefix := commandPrefix.FindIndex(tail)
	if prefix == nil {
		return unknownInvocation
	}
	// Decode only the operation and target of an already discovered refusal.
	// A closing Markdown delimiter is not part of an unquoted shell word.
	l := shellLexer{shellSource: shellSource{data: tail}, i: prefix[1]}
	var args []shellWordValue
	for len(args) < 4 && l.i < len(tail) {
		start := l.i
		word, _ := l.word(maxShellDepth, '`')
		if l.i == start {
			break
		}
		args = append(args, word)
		for l.i < len(tail) && (tail[l.i] == ' ' || tail[l.i] == '\t') {
			l.i++
		}
	}
	return operationReason(args)
}

const (
	unknownInvocation         = "Tessl invocation has no established ACR command contract"
	customInvocation          = "unknown or custom Tessl command has no established ACR command contract"
	unresolvedOperation       = "Tessl operation is selected at runtime and has no established ACR command contract"
	retiredMetadataDependency = "retired .tessl-plugin directory access has an unresolved metadata dependency"
	retiredManifestSuffix     = "/.tessl-plugin/plugin.json"
)

func operationReason(args []shellWordValue) string {
	if len(args) == 0 {
		return unknownInvocation
	}
	if !args[0].literal {
		return unresolvedOperation
	}
	command, subcommand := strings.ToLower(args[0].value), ""
	if len(args) > 1 {
		if !args[1].literal && (command == "plugin" || command == "skill") {
			return unresolvedOperation
		}
		subcommand = strings.ToLower(args[1].value)
	}
	switch {
	case command == "plugin" && subcommand == "lint":
		target := args[2:]
		if len(target) > 0 && target[0].literal && target[0].value == "--" {
			target = target[1:]
		}
		if len(target) > 0 && !target[0].literal {
			return "Tessl plugin lint has an unresolved validation target"
		}
		return "Tessl plugin lint is not a proven standalone validation of the selected repository-root package"
	case command == "skill" && subcommand == "lint":
		return "Tessl skill lint checks a skill, not the whole package validated by acr validate"
	case command == "lint":
		return "Tessl lint has no established whole-package validation contract"
	case command == "install":
		return "Tessl install leaves source identity, version selection and materialization unresolved"
	case command == "uninstall" || command == "update":
		return "Tessl dependency change has unresolved version and materialization effects"
	case command == "publish" || subcommand == "publish" && (command == "plugin" || command == "skill"):
		return "Tessl hosted publication has no local validation equivalent"
	case command == "review" || command == "eval":
		return "Tessl hosted checks or review policy have no local validation equivalent"
	case command == "config":
		return "Tessl config access has an unresolved state dependency"
	case command == "login":
		return "Tessl login has no established ACR authentication contract"
	default:
		return customInvocation
	}
}

func textCommandRefusals(data []byte, start int, findings map[int]string) {
	for _, pattern := range []*regexp.Regexp{textCommandPosition, knownCommand, otherCommand} {
		for _, match := range pattern.FindAllSubmatchIndex(data, -1) {
			for i := 2; i < len(match); i += 2 {
				if at := match[i]; at >= 0 && (findings[start+at] == "" || findings[start+at] == unresolvedShellContext) {
					findings[start+at] = commandReason(data[at:])
				}
			}
		}
	}
}

// Match on a masked copy, retaining original offsets for source locations.
func semanticRefusal(data []byte, metadata []sourceSpan, shells []shellSpan, findings map[int]string) string {
	prose := data
	if len(shells) != 0 {
		prose = bytes.Clone(data)
		for _, s := range shells {
			mask(prose[s.start:s.end])
		}
	}
	textCommandRefusals(prose, 0, findings)
	literalStateRefusals(data, metadata, findings)
	var offsets []int
	for at := range findings {
		offsets = append(offsets, at)
	}
	slices.Sort(offsets)
	var reasons []string
	line, last := 1, 0
	for _, at := range offsets {
		line += bytes.Count(data[last:at], []byte("\n"))
		last = at
		reasons = append(reasons, fmt.Sprintf("line %d: %s", line, findings[at]))
	}
	return strings.Join(reasons, "; ")
}

func literalStateRefusals(data []byte, metadata []sourceSpan, findings map[int]string) {
	for _, rule := range statePatterns {
		for _, match := range rule.pattern.FindAllIndex(data, -1) {
			findings[match[0]] = rule.reason
		}
	}
	for _, span := range metadata {
		for _, offset := range metadataOffsets(data[span.start:span.end]) {
			at := span.start + offset
			if _, exists := findings[at]; !exists {
				findings[at] = retiredMetadataDependency
			}
		}
	}
}

// Recognize decoded operations and complete action identities, including JSON
// lock keys. Historical URLs/comments alone confer no editing authority.
func workflowSemantic(body []byte) bool {
	var document yaml.Node
	if err := yaml.Unmarshal(body, &document); err == nil {
		var active func(*yaml.Node) bool
		active = func(node *yaml.Node) bool {
			if node.Kind == yaml.ScalarNode && (serviceAction(node.Value) || runtimeSemanticOperation([]byte(node.Value))) {
				return true
			}
			for _, child := range node.Content {
				if active(child) {
					return true
				}
			}
			return false
		}
		return active(&document)
	}
	return runtimeSemanticOperation(body)
}

var publicRepositoryURLs = regexp.MustCompile("https?://(?:github\\.com|gitlab\\.com|bitbucket\\.org|raw\\.githubusercontent\\.com)/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+[^\\s\"'`<>()\\[\\]{}]*")

func semanticScope(name string) string {
	if strings.HasPrefix(name, ".github/") {
		return "delivery"
	}
	if strings.HasPrefix(name, "tests/") || strings.Contains(name, "/templates/") || strings.HasSuffix(name, "_TEMPLATE.md") {
		return "runtime"
	}
	if strings.EqualFold(path.Ext(name), ".md") {
		return "instructions"
	}
	return "runtime"
}
