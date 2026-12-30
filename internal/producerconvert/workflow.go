package producerconvert

import (
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"reflect"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Renew this pin after each stable ACR release, with the workflow contract tests.
const publishWorkflow = `name: Publish ACR package
on:
  push:
    tags: ['v*']
permissions:
  contents: write
jobs:
  publish:
    uses: jbaruch/agentic-context-registry/.github/workflows/publish-package.yml@d3bc96b33b42293aecd1702c04aa94513a3dab1b
    with:
      path: .
      acr-version: v0.23.0
`
const publishWorkflowPath = ".github/workflows/acr-publish.yml"

// translateWorkflow accepts the observed two-step patch-version publisher and
// no implicit shell semantics. Independent jobs keep their original source
// bytes and original trigger in the old workflow; publishing gets its own tag
// workflow. Neither review gates nor dependent jobs have a translation.
func translateWorkflow(data []byte, selected string) ([]byte, publisherBinding, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, publisherBinding{}, err
	}
	if err := closedYAML(&doc); err != nil {
		return nil, publisherBinding{}, err
	}
	if len(doc.Content) != 1 {
		return nil, publisherBinding{}, fmt.Errorf("expected one workflow document")
	}
	top := doc.Content[0]
	if !keysOnly(top, "name", "on", "permissions", "jobs") {
		return nil, publisherBinding{}, fmt.Errorf("unknown workflow-level logic")
	}
	on := member(top, "on")
	var trigger any
	if on == nil {
		return nil, publisherBinding{}, fmt.Errorf("missing workflow trigger")
	}
	if err := on.Decode(&trigger); err != nil {
		return nil, publisherBinding{}, err
	}
	want := map[string]any{"push": map[string]any{"branches": []any{"main"}}}
	if !reflect.DeepEqual(trigger, want) {
		return nil, publisherBinding{}, fmt.Errorf("only push.branches: [main] has a supported tag-publication translation")
	}
	permissions := member(top, "permissions")
	if permissions != nil {
		if !keysOnly(permissions, "contents", "pull-requests") {
			return nil, publisherBinding{}, fmt.Errorf("unknown publication permissions")
		}
		if scalar(permissions, "contents") != "write" {
			return nil, publisherBinding{}, fmt.Errorf("explicit publication permissions must include contents: write")
		}
		for i := 1; i < len(permissions.Content); i += 2 {
			if permissions.Content[i].Value != "write" {
				return nil, publisherBinding{}, fmt.Errorf("unsupported publication permissions")
			}
		}
	}
	jobs := member(top, "jobs")
	if jobs == nil || jobs.Kind != yaml.MappingNode {
		return nil, publisherBinding{}, fmt.Errorf("missing jobs map")
	}
	found := -1
	for i := 0; i < len(jobs.Content); i += 2 {
		steps := member(jobs.Content[i+1], "steps")
		if steps == nil {
			continue
		}
		for _, step := range steps.Content {
			if scalar(step, "uses") != "tesslio/patch-version-publish@v1" {
				continue
			}
			if found >= 0 {
				return nil, publisherBinding{}, fmt.Errorf("multiple Tessl publishers require manual migration")
			}
			found = i
		}
	}
	if found < 0 {
		return nil, publisherBinding{}, fmt.Errorf("Tessl configuration outside a standalone publish job")
	}
	job := jobs.Content[found+1]
	if !keysOnly(job, "name", "runs-on", "steps") || scalar(job, "runs-on") != "ubuntu-latest" {
		return nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("mixed or unknown Tessl job"), "review and custom logic require manual migration")
	}
	steps := member(job, "steps")
	if steps == nil || steps.Kind != yaml.SequenceNode || len(steps.Content) != 2 {
		return nil, publisherBinding{}, fmt.Errorf("publish job must contain only checkout and patch-version-publish")
	}
	checkout, publish := steps.Content[0], steps.Content[1]
	if !keysOnly(checkout, "name", "uses") || scalar(checkout, "uses") != "actions/checkout@v4" {
		return nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("unrecognized checkout step"), "supported form is actions/checkout@v4 without options")
	}
	if !keysOnly(publish, "name", "uses", "with") || scalar(publish, "uses") != "tesslio/patch-version-publish@v1" {
		return nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("unrecognized publisher"), "supported form is tesslio/patch-version-publish@v1")
	}
	inputs := member(publish, "with")
	if !keysOnly(inputs, "path", "token") || scalar(inputs, "token") != publisherTokenExpression {
		return nil, publisherBinding{}, fmt.Errorf("unknown publisher inputs or token binding")
	}
	packagePath := scalar(inputs, "path")
	if packagePath == "" {
		packagePath = "."
	}
	if packagePath != selected {
		return nil, publisherBinding{}, fmt.Errorf("publisher path %q does not select %q", packagePath, selected)
	}
	for i := 0; i < len(jobs.Content); i += 2 {
		if i == found {
			continue
		}
		if member(jobs.Content[i+1], "needs") != nil {
			return nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("job %s has dependencies", jobs.Content[i].Value), "the file requires manual migration to preserve its policy")
		}
	}
	binding := publisherBinding{job: jobs.Content[found].Value, field: "with.token"}
	if len(jobs.Content) == 2 {
		return nil, binding, nil
	}
	if name := member(job, "name"); name != nil && (name.Kind != yaml.ScalarNode || name.Tag != "!!str") {
		return nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("publisher job name must be a string"), "the file requires manual migration")
	}
	// yaml.Node line numbers let us remove just this job without reformatting
	// any independent test job. Comments are retained with the surrounding file.
	lines := strings.SplitAfter(string(data), "\n")
	from := jobs.Content[found].Line - 1
	to := len(lines)
	if found+2 < len(jobs.Content) {
		to = jobs.Content[found+2].Line - 1
	} else {
		for i := 0; i < len(top.Content); i += 2 {
			if top.Content[i].Line > jobs.Line && top.Content[i].Line-1 < to {
				to = top.Content[i].Line - 1
			}
		}
	}
	// Comments and spacing before the next job belong to the retained
	// workflow. Keep them byte-for-byte, including its head comments.
	for to > from {
		trimmed := strings.TrimSpace(lines[to-1])
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			break
		}
		to--
	}
	retained := []byte(strings.Join(lines[:from], "") + strings.Join(lines[to:], ""))
	var remaining yaml.Node
	if err := yaml.Unmarshal(retained, &remaining); err != nil {
		return nil, publisherBinding{}, err
	}
	if jobReferences(remaining.Content[0], member(remaining.Content[0], "jobs"), jobs.Content[found].Value) {
		return nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("referenced publisher job %q must remain unchanged", jobs.Content[found].Value), "migrate this workflow manually")
	}
	// Line removal is proven only when the retained file decodes to the input
	// without the publisher job; flow-style maps and shared lines fail here.
	var before, after map[string]any
	if err := yaml.Unmarshal(data, &before); err != nil {
		return nil, publisherBinding{}, err
	}
	if err := yaml.Unmarshal(retained, &after); err != nil {
		return nil, publisherBinding{}, err
	}
	delete(before["jobs"].(map[string]any), jobs.Content[found].Value)
	if !reflect.DeepEqual(before, after) {
		return nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("removing the publisher job would change independent jobs"), "migrate this workflow manually")
	}
	return retained, binding, nil
}

func member(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
func scalar(node *yaml.Node, key string) string {
	value := member(node, key)
	if value == nil || value.Kind != yaml.ScalarNode {
		return ""
	}
	return value.Value
}
func keysOnly(node *yaml.Node, allowed ...string) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i < len(node.Content); i += 2 {
		ok := false
		for _, key := range allowed {
			if node.Content[i].Value == key {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}
func closedYAML(node *yaml.Node) error {
	if node.Kind == yaml.AliasNode || node.Anchor != "" {
		return fmt.Errorf("YAML aliases and anchors require manual migration")
	}
	if node.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || seen[key.Value] || key.Value == "<<" {
				return fmt.Errorf("duplicate, merged or non-string YAML key at line %d", key.Line)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range node.Content {
		if err := closedYAML(child); err != nil {
			return err
		}
	}
	return nil
}
