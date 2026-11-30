package producerconvert

import (
	"bytes"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Refusals recognize literal operation syntax, never infer arbitrary behavior.
var semanticPatterns = []struct {
	pattern *regexp.Regexp
	reason  string
}{
	{regexp.MustCompile("(?m)(?:^|[;&|()>`]|\\b(?:exec|command|env|sudo|then|do|if)\\s+)\\s*tessl(?:[\\s`]|$)|[\"']tessl[\"']"), "unknown or custom Tessl command requires manual migration"},
	{regexp.MustCompile(`(?i)\btessl\s+(?:--?[^\s]+\s+)*(install|uninstall|update|publish|review|login|plugin|lint|init|tile|build)\b`), "Tessl command/dependency operation has no deterministic semantic translation"},
	{regexp.MustCompile(`(?i)(?:tessl(?:-lock|-package)?\.json|\.tessl-plugin/plugin\.json)`), "Tessl configuration/manifest reference requires manual migration; state, pins and rollback cannot be inferred"},
	{regexp.MustCompile(`\bTESSL_[A-Z0-9_]+\b`), "custom Tessl environment or dynamic path operation requires manual migration"},
	{regexp.MustCompile(`\.tessl/(?:RULES\.md|tiles/|config|cache|plugins/\$)`), "custom Tessl state or dynamic installed path requires manual migration"},
}

// Runtime/support files can construct a metadata path from separate components,
// using either platform's separators. Recognize the explicit directory component
// without interpreting the program. Markdown instructions receive the same check
// on the code a reader copies and runs; their prose and legal notices keep the
// literal-operation checks above.
var retiredMetadataDirectory = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_.-])\.tessl-plugin(?:$|[^a-z0-9_.-])`)

func runtimeSemanticOperation(data []byte) string {
	data = publicRepositoryURLs.ReplaceAll(data, nil)
	return retiredMetadataReason(semanticOperation(data), data, "explicit retired .tessl-plugin directory reference requires manual migration")
}

func instructionSemanticOperation(data []byte) string {
	data = publicRepositoryURLs.ReplaceAll(data, nil)
	return retiredMetadataReason(semanticOperation(data), markdownCode(data), "executable Markdown example references the retired .tessl-plugin directory and requires manual migration")
}

type statementContext struct{ notice, checkoutData, executable bool }

func producerOperations(name, relative string, data []byte, context statementContext, base int) *sourceProblem {
	var reason string
	var code []byte
	switch {
	case context.notice:
		reason = semanticOperation(data)
	case context.checkoutData && (relative == ".gitignore" || relative == "CHANGELOG.md"):
		return nil // Their own formats decide what is an operation.
	case context.executable || semanticScope(name) != "instructions" || relative == "CHANGELOG.md":
		reason, code = runtimeSemanticOperation(data), data
	default:
		reason, code = instructionSemanticOperation(data), markdownCode(data)
	}
	if reason == "" {
		return nil
	}
	return operationProblem(reason, data, code, base)
}

func sourceLine(data []byte, offset int) int {
	return 1 + bytes.Count(data[:offset], []byte{'\n'})
}

// Operation diagnostics carry locations, never the matched text.
type sourceSpan struct{ start, end int }

func operationSpans(data []byte, retiredCode []byte, base int) []sourceSpan {
	var spans []sourceSpan
	add := func(body []byte, pattern *regexp.Regexp) {
		for _, match := range pattern.FindAllIndex(body, -1) {
			// Patterns may consume delimiters. Anchor the diagnostic on the
			// operation itself, not unchanged whitespace around it.
			const delim = " \t\r\n;&|()>`\"'"
			start := match[1] - len(bytes.TrimLeft(body[match[0]:match[1]], delim))
			end := start + len(bytes.TrimRight(body[start:match[1]], delim))
			spans = append(spans, sourceSpan{base + start, base + end})
		}
	}
	masked := bytes.Clone(data)
	for _, match := range publicRepositoryURLs.FindAllIndex(masked, -1) {
		blankText(masked[match[0]:match[1]])
	}
	for _, rule := range semanticPatterns {
		add(masked, rule.pattern)
	}
	add(retiredCode, retiredMetadataDirectory)
	return spans
}

func operationLines(data []byte) []int {
	var lines []int
	for _, span := range operationSpans(data, data, 0) {
		lines = append(lines, sourceLine(data, span.end-1))
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

func retiredMetadataReason(reason string, code []byte, subject string) string {
	if !retiredMetadataDirectory.Match(code) {
		return reason
	}
	if reason != "" {
		reason += "; "
	}
	return reason + subject + "; preserve metadata-dependent behavior before removing its manifest"
}

func semanticOperation(data []byte) string {
	data = publicRepositoryURLs.ReplaceAll(data, nil)
	var reasons []string
	for _, rule := range semanticPatterns {
		if rule.pattern.Match(data) {
			reasons = append(reasons, rule.reason)
		}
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
			if node.Kind == yaml.ScalarNode && (serviceAction(node.Value) || runtimeSemanticOperation(publicRepositoryURLs.ReplaceAll([]byte(node.Value), nil)) != "") {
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
	return runtimeSemanticOperation(publicRepositoryURLs.ReplaceAll(body, nil)) != ""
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
