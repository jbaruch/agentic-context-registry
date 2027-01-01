package adapter

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Selection describes the agents and shared skill surface visible in a project.
type Selection struct {
	// Agents is every agent whose outputs the project holds.
	Agents []string
	// SharedSkills is the sharedSkills layout of agents.yaml.
	SharedSkills bool
}

// ConflictKind names one reason realization refuses a selection.
type ConflictKind string

const (
	// ConflictAntigravityRuleContent: the root already exceeds the rule limit
	// or includes content whose expanded size cannot be verified.
	ConflictAntigravityRuleContent ConflictKind = "antigravity_rule_content"
	// ConflictSkillCopies identifies roots delivering duplicate package skills.
	ConflictSkillCopies ConflictKind = "skill_copies"
	// ConflictGrokRuleHost: package rules land in a file Grok does not load,
	// or in two files it loads both of.
	ConflictGrokRuleHost    ConflictKind = "grok_rule_host"
	ConflictPackageScripts  ConflictKind = "package_scripts"
	ConflictRootRuleHost    ConflictKind = "root_rule_host"
	ConflictCopilotRuleHost ConflictKind = "copilot_rule_host"
)

// AntigravityRuleFile is the only file Antigravity reads package rules from.
const AntigravityRuleFile = "AGENTS.md"

// ReadsSharedRootRules identifies clients that read AGENTS.md alongside their own native files.
func ReadsSharedRootRules(agent string) bool {
	return agent == "cursor" || agent == "antigravity" || agent == "grok" || agent == "copilot"
}

// SelectionConflict is one refusal. Agents lists the selected agents that
// form it, ordered so the first is the one realization tells the operator to
// remove.
type SelectionConflict struct {
	Kind   ConflictKind
	Agents []string
	Trees  []string
	Detail string
}

// Equal reports whether both conflicts are the same refusal of the same agents.
func (conflict SelectionConflict) Equal(other SelectionConflict) bool {
	return conflict.Kind == other.Kind && slices.Equal(conflict.Agents, other.Agents)
}

func (selection Selection) has(agent string) bool {
	return slices.Contains(selection.Agents, agent)
}

// present filters agents down to the selected ones, keeping their order.
func (selection Selection) present(agents ...string) []string {
	return slices.DeleteFunc(agents, func(agent string) bool { return !selection.has(agent) })
}

// AntigravityScripts reports whether a selected companion exposes standalone scripts.
func (selection Selection) AntigravityScripts() bool {
	return selection.has("codex") || selection.has("cursor") || selection.has("claude-code")
}

// HookImporters lists the other selected hosts that also run the package
// hooks agent writes. Grok runs .claude/settings.json and .cursor/hooks.json
// entries, and Cursor runs .claude/settings.json entries; each also runs its
// own native copy, so agent's copy stands down under them.
func (selection Selection) HookImporters(agent string) []string {
	switch agent {
	case "claude-code":
		return selection.present("grok", "cursor")
	case "cursor":
		return selection.present("grok")
	}
	return nil
}

// RuleHostConflicts lists the refusals of a rule-shipping package that depend
// on where the project's instruction files put package rules for agents. It
// runs the host planning realization runs, so it reads the project and writes
// nothing. An error is a project realization cannot plan at all.
func RuleHostConflicts(project Snapshot, agents []string, compiler interface {
	SharedCompiler
	MarkdownUnmanagedFragments(string, []byte) ([][]byte, error)
}, source []byte, preview func() ([]byte, error)) ([]SelectionConflict, error) {
	selection := Selection{Agents: agents}
	planned := make(map[string]bool, len(agents))
	for _, agent := range agents {
		planned[agent] = true
	}
	_, err := planRuleHosts(project, planned, compiler, sourceCandidates(source, planned), planned)
	var refused *visibleRuleHostError
	if errors.As(err, &refused) {
		return []SelectionConflict{{Kind: refused.kind, Agents: refused.agents, Detail: refused.Error()}}, nil
	}
	if err != nil {
		return nil, err
	}
	if !selection.has("antigravity") {
		return nil, nil
	}
	if preview != nil {
		content, err := preview()
		if err != nil {
			return []SelectionConflict{{Kind: ConflictAntigravityRuleContent, Agents: []string{"antigravity"}, Detail: "cannot verify proposed AGENTS.md: " + err.Error()}}, nil
		}
		if VerifyAntigravityRuleContent(content) != nil {
			reason := strings.TrimSuffix(AntigravitySizeNote(len(content)), ".")
			if antigravityInlineInclude.Match(content) {
				reason = "proposed AGENTS.md contains an inline include whose expanded size cannot be verified"
			}
			return []SelectionConflict{{Kind: ConflictAntigravityRuleContent, Agents: []string{"antigravity"}, Detail: reason}}, nil
		}
		return nil, nil
	}
	if len(source) > 0 && VerifyAntigravityRuleContent(source) != nil {
		return []SelectionConflict{{Kind: ConflictAntigravityRuleContent, Agents: []string{"antigravity"}}}, nil
	}
	root, err := project.ReadFile(AntigravityRuleFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if VerifyAntigravityRuleContent(root.Content) == nil {
		return nil, nil
	}
	// Package resolution can replace managed blocks. Check the bytes that
	// must survive, keeping fragments separate when scanning for includes.
	fragments, err := compiler.MarkdownUnmanagedFragments(AntigravityRuleFile, root.Content)
	if err != nil {
		return nil, err
	}
	size := 0
	for _, fragment := range fragments {
		size += len(fragment)
		if size > AntigravityRuleFileLimit || VerifyAntigravityRuleContent(fragment) != nil {
			return []SelectionConflict{{Kind: ConflictAntigravityRuleContent, Agents: []string{"antigravity"}}}, nil
		}
	}
	return nil, nil
}

// AntigravityRuleFileLimit is the native byte limit for root instructions.
const AntigravityRuleFileLimit = 24_000

const antigravitySizePrefix = "Antigravity reads "

// AntigravitySizeNote states the size of an oversized root AGENTS.md. Setup
// and realization print this one sentence wherever they report that size.
func AntigravitySizeNote(size int) string {
	return fmt.Sprintf("%s%s bytes; AGENTS.md would be %s.", antigravitySizePrefix, groupDigits(AntigravityRuleFileLimit), groupDigits(size))
}

// IsAntigravitySizeNote reports whether note is an AntigravitySizeNote.
func IsAntigravitySizeNote(note string) bool {
	return strings.HasPrefix(note, antigravitySizePrefix)
}

func groupDigits(n int) string {
	digits := strconv.Itoa(n)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

var antigravityInlineInclude = regexp.MustCompile(`@\[[^\]]*\]\([^)]+\)`)

// TruncationError reports a root AGENTS.md over the Antigravity rule file limit.
type TruncationError struct{ Size int }

func (err *TruncationError) Error() string {
	return fmt.Sprintf("Antigravity would truncate AGENTS.md (%d bytes; limit %d bytes). Preserve existing instructions in a separate document and shorten root AGENTS.md or the package rules", err.Size, AntigravityRuleFileLimit)
}

// VerifyAntigravityRuleContent checks the root bytes Antigravity will load.
func VerifyAntigravityRuleContent(content []byte) error {
	if match := antigravityInlineInclude.FindIndex(content); match != nil {
		line := bytes.Count(content[:match[0]], []byte{'\n'}) + 1
		return fmt.Errorf("AGENTS.md:%d: ACR cannot verify Antigravity's %d-byte rule limit after expanding @[label](path). Replace the inline include with an ordinary Markdown link or move it to a separate native rule file. If the include comes from a package rule, update that package first", line, AntigravityRuleFileLimit)
	}
	if size := len(content); size > AntigravityRuleFileLimit {
		return &TruncationError{Size: size}
	}
	return nil
}
