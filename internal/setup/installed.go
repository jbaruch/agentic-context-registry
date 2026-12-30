package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// Host is the read-only view of the machine that Installed inspects. The zero
// value has no home directory and no commands, so it finds nothing: a test
// passes the Host it wants and never observes the machine it runs on.
type Host struct {
	// Home is the operator's home directory, or empty when it is unknown.
	Home string
	// LookPath resolves a command name on PATH; nil means no command resolves.
	LookPath func(name string) (string, error)
}

// LocalHost describes the machine acr is running on. A home directory the
// platform cannot name is left empty, which Installed reads as no evidence.
func LocalHost() Host {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return Host{Home: home, LookPath: exec.LookPath}
}

// installation is the machine-level evidence for one agent: the CLI names it
// installs on PATH and its configuration directory below the home directory.
type installation struct {
	agent    string
	commands []string
	homeDir  string
}

// installations is ordered like SupportedAgents.
var installations = []installation{
	{agent: "claude-code", commands: []string{"claude"}, homeDir: ".claude"},
	{agent: "codex", commands: []string{"codex"}, homeDir: ".codex"},
	{agent: "cursor", commands: []string{"cursor-agent", "cursor"}, homeDir: ".cursor"},
	{agent: "antigravity", commands: []string{"agy", "antigravity"}, homeDir: filepath.Join(".gemini", "antigravity")},
	{agent: "grok", commands: []string{"grok"}, homeDir: ".grok"},
	{agent: "copilot", commands: []string{"copilot"}, homeDir: ".copilot"},
}

// InstalledExecutables lists agents with an executable on an absolute PATH entry.
func InstalledExecutables() []string {
	return Installed(Host{LookPath: func(name string) (string, error) {
		path, err := exec.LookPath(name)
		if err == nil && !filepath.IsAbs(path) {
			return "", exec.ErrDot
		}
		return path, err
	}})
}

// Installed reports which supported agents the machine has, in SupportedAgents
// order: an agent counts when one of its CLIs resolves on PATH or its home
// configuration directory exists. It only looks, and it cannot fail. A home
// directory that is unknown or unreadable, or a path that is not a directory,
// is the absence of evidence, never an error, because an operator whose home
// acr cannot read must still be able to set up a project.
func Installed(host Host) []string {
	installed := make([]string, 0, len(installations))
	for _, candidate := range installations {
		if host.hasCommand(candidate.commands) || host.hasHomeDirectory(candidate.homeDir) {
			installed = append(installed, candidate.agent)
		}
	}
	return installed
}

func (host Host) hasCommand(names []string) bool {
	if host.LookPath == nil {
		return false
	}
	for _, name := range names {
		if _, err := host.LookPath(name); err == nil {
			return true
		}
	}
	return false
}

func (host Host) hasHomeDirectory(name string) bool {
	if host.Home == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(host.Home, name))
	return err == nil && info.IsDir()
}

// Layout is what setup knows of the project an agent selection is realized
// into, including the verified package contents when available.
type Layout struct {
	// SharedSkills is the sharedSkills setting stored in agents.yaml.
	SharedSkills bool
	// OfferDeliveryChoice defers host and consumer choices to the capability preflight.
	OfferDeliveryChoice bool
	// Contents is nil before a command has verified its packages.
	Contents *cli.PackageContents
	// RuleHosts reports the conflicts that depend on the project's
	// instruction files, as adapter.RuleHostConflicts does. Nil reports none.
	RuleHosts func(agents []string) []adapter.SelectionConflict
}

// Conflicts asks realization's own predicate about agents as one whole
// selection. An empty answer is the only one that lets setup write agents or
// print a command that selects them.
func (layout Layout) Conflicts(agents []string) []adapter.SelectionConflict {
	selection := adapter.Selection{Agents: agents, SharedSkills: layout.SharedSkills, Rules: true, Skills: true}
	if layout.Contents != nil {
		selection.Rules, selection.Skills, selection.Scripts = layout.Contents.Rules, layout.Contents.Skills, layout.Contents.Scripts
		if selection.Skills && slices.Contains(agents, "antigravity") {
			selection.SharedSkills = true
		}
	}
	conflicts := selection.Conflicts()
	if layout.RuleHosts != nil {
		conflicts = append(conflicts, layout.RuleHosts(agents)...)
	}
	if layout.OfferDeliveryChoice && slices.Contains(agents, "antigravity") {
		conflicts = slices.DeleteFunc(conflicts, func(c adapter.SelectionConflict) bool {
			return c.Kind == adapter.ConflictAntigravityRules || c.Kind == adapter.ConflictCursorRules ||
				c.Kind == adapter.ConflictPackageScripts && slices.Contains(c.Agents, "antigravity")
		})
	}
	return conflicts
}

// Withheld is an agent Compatible left out and the refusal it would cause.
type Withheld struct {
	Agent    string
	Conflict adapter.SelectionConflict
}

// Compatible splits candidates into the agents realization accepts beside
// kept and the ones withheld, sorted by agent. kept is a selection setup must
// not shrink: the agents the project tree shows, or the ones agents.yaml
// stores. Its agents always stay, and a refusal it already causes on its own
// withholds nobody; realization reports that one once a package triggers it. Each other
// refusal withholds the first of its agents that is not kept, which is the
// one realization tells the operator to remove.
func Compatible(kept, candidates []string, layout Layout) (selected []string, withheld []Withheld) {
	return compatible(kept, candidates, layout, false)
}

// CompatibleDefaults prefers project agents for initial setup, but can
// withhold a project agent when the verified package would conflict.
func CompatibleDefaults(project, installed []string, layout Layout) (selected []string, withheld []Withheld) {
	return compatible(project, installed, layout, true)
}

func compatible(kept, candidates []string, layout Layout, initial bool) (selected []string, withheld []Withheld) {
	selected = Union(kept, candidates)
	existing := layout.Conflicts(Union(kept))
	for {
		conflicts := layout.Conflicts(selected)
		conflict, agent, found := firstAdded(conflicts, existing, kept)
		if !found {
			if !initial || len(conflicts) == 0 {
				break
			}
			// Before resolution, keep project detections except for conflicts
			// with Grok skill trees or the project's instruction files.
			conflict = conflicts[0]
			if layout.Contents == nil {
				index := slices.IndexFunc(conflicts, func(c adapter.SelectionConflict) bool {
					return c.Kind == adapter.ConflictGrokSkillTrees
				})
				if index >= 0 {
					conflict = conflicts[index]
				} else if layout.RuleHosts != nil {
					refusals := layout.RuleHosts(selected)
					if len(refusals) == 0 {
						break
					}
					conflict = refusals[0]
				} else {
					break
				}
			}
			agent = conflict.Agents[0]
		}
		selected = slices.DeleteFunc(selected, func(other string) bool { return other == agent })
		withheld = append(withheld, Withheld{Agent: agent, Conflict: conflict})
	}
	// Undo removals whose conflict disappeared when another agent was
	// withheld. Try the most recently removed agents first.
	for index, held := range slices.Backward(withheld) {
		trial := Union(selected, []string{held.Agent})
		if len(layout.Conflicts(trial)) == 0 {
			selected = trial
			withheld = slices.Delete(withheld, index, index+1)
		}
	}
	sort.Slice(withheld, func(left, right int) bool { return withheld[left].Agent < withheld[right].Agent })
	return selected, withheld
}

// firstAdded finds the first conflict that kept does not already cause and
// the agent to withhold for it.
func firstAdded(conflicts, existing []adapter.SelectionConflict, kept []string) (adapter.SelectionConflict, string, bool) {
	for _, conflict := range conflicts {
		if slices.ContainsFunc(existing, conflict.Equal) {
			continue
		}
		for _, agent := range conflict.Agents {
			if !slices.Contains(kept, agent) {
				return conflict, agent, true
			}
		}
	}
	return adapter.SelectionConflict{}, "", false
}

// Union merges agent lists into one sorted list without duplicates.
func Union(lists ...[]string) []string {
	seen := map[string]bool{}
	merged := []string{}
	for _, list := range lists {
		for _, agent := range list {
			if !seen[agent] {
				seen[agent] = true
				merged = append(merged, agent)
			}
		}
	}
	sort.Strings(merged)
	return merged
}
