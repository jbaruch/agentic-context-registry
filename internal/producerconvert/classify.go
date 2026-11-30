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

var (
	commandPosition = regexp.MustCompile("(?m)(?:^|[;&|()`]|\\b(?:exec|command|env|sudo|then|do|if)\\s+)\\s*(tessl)(?:\\s|$)|[\"'](tessl)[\"']")
	knownCommand    = regexp.MustCompile(`(?i)\b(tessl)\s+(?:--?[^\s]+\s+)*(install|uninstall|update|publish|review|login|plugin|lint|init|tile|build)\b`)
	otherCommand    = regexp.MustCompile(`(?i)\b(tessl)[ \t]+(?:skill[ \t]+(?:lint|publish)|config[ \t]+(?:get|set|list|add|remove)|eval[ \t]+(?:run|lint))\b|["'](tessl)[ \t]+`)
	commandWords    = regexp.MustCompile(`(?i)^tessl[ \t]+(?:--?[^ \t]+[ \t]+)*([a-z-]+)(?:[ \t]+([a-z-]+))?`)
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
	if commandPosition.Match(data) || knownCommand.Match(data) || len(metadataOffsets(data)) != 0 {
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
	words := commandWords.FindSubmatchIndex(tail)
	if words == nil {
		return "Tessl invocation has no established ACR command contract"
	}
	command := strings.ToLower(string(tail[words[2]:words[3]]))
	subcommand := ""
	if words[4] >= 0 {
		subcommand = strings.ToLower(string(tail[words[4]:words[5]]))
	}
	switch {
	case command == "plugin" && subcommand == "lint":
		target := bytes.TrimLeft(tail[words[1]:], " \t")
		if end := bytes.IndexAny(target, " \t\r\n"); end >= 0 {
			target = target[:end]
		}
		if bytes.ContainsAny(target, "$*?{") || bytes.HasPrefix(target, []byte("~")) {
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
		return "unknown or custom Tessl command has no established ACR command contract"
	}
}

// Match on a masked copy, retaining original offsets for source locations.
func semanticRefusal(data []byte, metadata []sourceSpan) string {
	findings := map[int]string{}
	for _, pattern := range []*regexp.Regexp{commandPosition, knownCommand, otherCommand} {
		for _, match := range pattern.FindAllSubmatchIndex(data, -1) {
			at := match[2]
			if at < 0 {
				at = match[4]
			}
			findings[at] = commandReason(data[at:])
		}
	}
	for _, rule := range statePatterns {
		for _, match := range rule.pattern.FindAllIndex(data, -1) {
			findings[match[0]] = rule.reason
		}
	}
	for _, span := range metadata {
		for _, offset := range metadataOffsets(data[span.start:span.end]) {
			at := span.start + offset
			if _, exists := findings[at]; !exists {
				findings[at] = "retired .tessl-plugin directory access has an unresolved metadata dependency"
			}
		}
	}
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
