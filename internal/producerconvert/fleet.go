package producerconvert

import (
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"reflect"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v4"
	"golang.org/x/mod/semver"
)

const (
	patchPublisher = "tesslio/patch-version-publish"
	fleetPublisher = "jbaruch/coding-policy/.github/workflows/publish-plugin.yml"
	// The fleet revision whose input contract and defaults were read:
	// frequent-flyer-advocate 142babbb pins it.
	fleetPublisherRef = "af116ebf18a7c46a672bf176064908736bc8ac28"
	branchPublisher   = "jbaruch/agentic-context-registry/.github/workflows/publish-from-branch.yml"
)

// fleetPublisherPin is the merged ACR commit carrying publish-from-branch.yml
// and scripts/publish-from-branch.py; translated callers pin both to it.
// Renew after each stable release. Verify the pinned script and CLI can
// publish the highest schema conversion emits (currently v4 for exclude).
const fleetPublisherPin = "1a80595d89fba49b5bae626f8b537633216d816d"

// changelogVersion matches a released CHANGELOG.md heading, such as the
// fleet stamp "## 0.9.40 — 2026-11-10".
var changelogVersion = regexp.MustCompile(`(?m)^## \[?v?([0-9]+\.[0-9]+\.[0-9]+)\b`)

// fleetReleased is the highest version a fleet caller shows as released by
// Tessl: the manifest version, which the fleet commits back after each
// publish, or a higher root CHANGELOG.md heading. The first ACR release must
// exceed it, as the fleet's auto-bump would.
func fleetReleased(manifestVersion string, files tree) string {
	released := manifestVersion
	for _, match := range changelogVersion.FindAllStringSubmatch(string(files["CHANGELOG.md"].Content), -1) {
		if semver.Compare("v"+match[1], "v"+released) > 0 {
			released = match[1]
		}
	}
	return released
}

// publisherRoute names the translator selected by decoded `uses` values only,
// so comments and strings never change routing. Anything else is empty.
func publisherRoute(data []byte) string {
	var top map[string]any
	if yaml.Unmarshal(data, &top) != nil {
		return ""
	}
	jobs, _ := top["jobs"].(map[string]any)
	patch, fleet := 0, 0
	for _, value := range jobs {
		job, _ := value.(map[string]any)
		if uses, ok := job["uses"].(string); ok && actionIdentity(uses) == fleetPublisher {
			fleet++
		}
		steps, _ := job["steps"].([]any)
		for _, item := range steps {
			step, _ := item.(map[string]any)
			if uses, ok := step["uses"].(string); ok && actionIdentity(uses) == patchPublisher {
				patch++
			}
		}
	}
	switch {
	case patch == 1 && fleet == 0:
		return patchPublisher
	case fleet == 1 && patch == 0:
		return fleetPublisher
	}
	return ""
}

// translateFleet rewrites one fleet caller in place for publish-from-branch.yml.
// Triggers, permissions and every other job keep their bytes; the result must
// decode to the input with exactly the publisher edits, or it is refused.
func translateFleet(data []byte, selected string, files tree) ([]byte, []string, publisherBinding, error) {
	if selected != "." {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet publication supports only a repository-root package")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, publisherBinding{}, err
	}
	if err := closedYAML(&doc); err != nil {
		return nil, nil, publisherBinding{}, err
	}
	if len(doc.Content) != 1 {
		return nil, nil, publisherBinding{}, fmt.Errorf("expected one workflow document")
	}
	top := doc.Content[0]
	if !keysOnly(top, "name", "on", "permissions", "jobs") {
		return nil, nil, publisherBinding{}, fmt.Errorf("unknown workflow-level logic")
	}
	if err := branchTrigger(member(top, "on")); err != nil {
		return nil, nil, publisherBinding{}, err
	}
	jobs := member(top, "jobs")
	if jobs == nil || jobs.Kind != yaml.MappingNode || jobs.Style&yaml.FlowStyle != 0 {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet caller needs a block-style jobs map")
	}
	found := -1
	for i := 0; i < len(jobs.Content); i += 2 {
		if actionIdentity(scalar(jobs.Content[i+1], "uses")) == fleetPublisher {
			found = i
		}
	}
	if found < 0 {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet publisher job not found")
	}
	id, job := jobs.Content[found].Value, jobs.Content[found+1]
	if job.Style&yaml.FlowStyle != 0 || !keysOnly(job, "name", "uses", "secrets", "with", "permissions") {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet job %s has conditions or options without a proven translation", id)
	}
	uses := member(job, "uses")
	if uses.Style != 0 || uses.Value != fleetPublisher+"@"+fleetPublisherRef {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet publisher must be pinned to the reviewed revision %s", fleetPublisherRef)
	}
	if name := member(job, "name"); name != nil && (name.Kind != yaml.ScalarNode || name.Tag != "!!str" || strings.Contains(name.Value, "${{")) {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet job name must be a literal string")
	}
	permissions := member(job, "permissions")
	if permissions == nil {
		permissions = member(top, "permissions")
	}
	if permissions == nil || permissions.Kind != yaml.MappingNode || scalar(permissions, "contents") != "write" || scalar(permissions, "id-token") != "write" {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet caller must grant contents: write and id-token: write, as the fleet publisher requires")
	}
	secrets := member(job, "secrets")
	var binding publisherBinding
	if secrets != nil && !(secrets.Kind == yaml.ScalarNode && secrets.Value == "inherit") &&
		!(keysOnly(secrets, tesslToken) && len(secrets.Content) == 2 && secrets.Style&yaml.FlowStyle == 0 && scalar(secrets, tesslToken) == publisherTokenExpression) {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet job forwards secrets beyond TESSL_TOKEN")
	}
	if secrets != nil && secrets.Kind == yaml.MappingNode {
		binding = publisherBinding{job: id, field: "secrets." + tesslToken}
	}
	inputs := member(job, "with")
	if inputs == nil || inputs.Kind != yaml.MappingNode || inputs.Style&yaml.FlowStyle != 0 || len(inputs.Content) == 0 {
		return nil, nil, publisherBinding{}, fmt.Errorf("fleet job needs a block-style with map")
	}
	var notes []string
	dropped := map[string]bool{}
	for i := 0; i < len(inputs.Content); i += 2 {
		key, value := inputs.Content[i].Value, inputs.Content[i+1]
		if value.Kind != yaml.ScalarNode || value.Line != inputs.Content[i].Line || value.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 || strings.Contains(value.Value, "${{") {
			return nil, nil, publisherBinding{}, fmt.Errorf("fleet input %s must be a one-line literal", key)
		}
		switch key {
		case "stamp-changelog":
			if value.Tag != "!!bool" {
				return nil, nil, publisherBinding{}, fmt.Errorf("stamp-changelog must be a literal boolean")
			}
		case "publish-mode":
			if value.Value != "auto-bump" {
				return nil, nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("publish-mode %q has no ACR translation", value.Value), "only the default auto-bump is supported")
			}
			dropped[key] = true
		case "pre-publish-script":
			state, exists := files[strings.TrimPrefix(value.Value, "./")]
			if !exists || state.Directory || state.Link != "" {
				return nil, nil, publisherBinding{}, fmt.Errorf("pre-publish-script %q must be a committed regular file", value.Value)
			}
		case "python-version":
		case "skill-review-credit-outage":
			if value.Value != "skip" && value.Value != "fail" {
				return nil, nil, publisherBinding{}, fmt.Errorf("unknown skill-review-credit-outage %q", value.Value)
			}
			dropped[key] = true
			notes = append(notes, "skill-review-credit-outage is removed with the Tessl skill review it configured.")
		default:
			return nil, nil, publisherBinding{}, fmt.Errorf("fleet input %s has no proven translation", key)
		}
	}
	if jobReferences(top, jobs, id) {
		return nil, nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("another job depends on fleet job %s", id), "migrate this workflow manually")
	}

	lines := strings.SplitAfter(string(data), "\n")
	remove := map[int]bool{}
	if secrets != nil {
		removeEntry(lines, remove, member(job, "secrets"), keyOf(job, "secrets"))
	}
	for i := 0; i < len(inputs.Content); i += 2 {
		if dropped[inputs.Content[i].Value] {
			removeEntry(lines, remove, inputs.Content[i+1], inputs.Content[i])
		}
	}
	target := branchPublisher + "@" + fleetPublisherPin
	usesLine := lines[uses.Line-1]
	lines[uses.Line-1] = usesLine[:uses.Column-1] + target + usesLine[uses.Column-1+len(uses.Value):]
	// Quoted: an all-digit or exponent-shaped SHA must stay a string.
	insertAt := lastLine(inputs) - 1
	var out strings.Builder
	for i, line := range lines {
		if !remove[i] {
			out.WriteString(line)
		}
		if i == insertAt {
			if !remove[i] && !strings.HasSuffix(line, "\n") {
				out.WriteString("\n")
			}
			out.WriteString(strings.Repeat(" ", inputs.Content[0].Column-1) + "acr-version: '" + fleetPublisherPin + "'\n")
		}
	}
	result := []byte(out.String())

	var before, after map[string]any
	if err := yaml.Unmarshal(data, &before); err != nil {
		return nil, nil, publisherBinding{}, err
	}
	if err := yaml.Unmarshal(result, &after); err != nil {
		return nil, nil, publisherBinding{}, fmt.Errorf("translated workflow does not parse: %v", err)
	}
	// Edit the decoded input in place into the only accepted result.
	want := before["jobs"].(map[string]any)[id].(map[string]any)
	want["uses"] = target
	delete(want, "secrets")
	with := want["with"].(map[string]any)
	for key := range dropped {
		delete(with, key)
	}
	with["acr-version"] = fleetPublisherPin
	if !reflect.DeepEqual(before, after) {
		return nil, nil, publisherBinding{}, diagnostic.WithAdvice(fmt.Errorf("translation would change workflow content beyond the publisher job"), "migrate this workflow manually")
	}
	return result, notes, binding, nil
}

// branchTrigger accepts only branch pushes, optionally with manual dispatch:
// the triggers publish-from-branch.yml supports with the fleet's behavior.
func branchTrigger(on *yaml.Node) error {
	var trigger map[string]any
	if on == nil || on.Decode(&trigger) != nil {
		return fmt.Errorf("fleet trigger must be a push to named branches")
	}
	for event, value := range trigger {
		switch event {
		case "push":
			push, _ := value.(map[string]any)
			branches, _ := push["branches"].([]any)
			if len(push) != 1 || len(branches) == 0 {
				return fmt.Errorf("fleet trigger must be a push to named branches")
			}
			for _, branch := range branches {
				if name, ok := branch.(string); !ok || name == "" {
					return fmt.Errorf("fleet trigger branches must be literal names")
				}
			}
		case "workflow_dispatch":
			if dispatch, _ := value.(map[string]any); value != nil && len(dispatch) != 0 {
				return fmt.Errorf("workflow_dispatch inputs have no proven translation")
			}
		default:
			return fmt.Errorf("fleet trigger %s has no proven translation", event)
		}
	}
	if trigger["push"] == nil {
		return fmt.Errorf("fleet trigger must be a push to named branches")
	}
	return nil
}

func keyOf(node *yaml.Node, key string) *yaml.Node {
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i]
		}
	}
	return nil
}

// removeEntry marks a block mapping entry's lines, with the comment lines
// directly above it at the same indentation, which describe only that entry.
func removeEntry(lines []string, remove map[int]bool, value, key *yaml.Node) {
	end := lastLine(value)
	for line := key.Line - 1; line < end; line++ {
		remove[line] = true
	}
	indent := strings.Repeat(" ", key.Column-1) + "#"
	for line := key.Line - 2; line >= 0 && strings.HasPrefix(lines[line], indent); line-- {
		remove[line] = true
	}
}

func lastLine(node *yaml.Node) int {
	line := node.Line
	for _, child := range node.Content {
		if last := lastLine(child); last > line {
			line = last
		}
	}
	return line
}
