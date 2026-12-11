package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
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

// Conflicts reports whether agent and one of selected form the pair
// realization refuses once a package ships a hook: grok beside claude-code or
// cursor. Setup runs before any package is resolved, so it cannot know
// whether a hook will arrive; it treats the pair as conflicting outright
// rather than offer a default that the first hook-carrying package breaks.
func Conflicts(agent string, selected []string) bool {
	for _, other := range selected {
		if agent == "grok" && isGrokCompanion(other) || other == "grok" && isGrokCompanion(agent) {
			return true
		}
	}
	return false
}

// isGrokCompanion names the agents whose hook and skill files Grok also loads.
func isGrokCompanion(agent string) bool {
	return agent == "claude-code" || agent == "cursor"
}

// CompatibleDefault splits detected agents into the set safe to pre-select
// together and the ones withheld from it. project holds the agents the
// project tree shows evidence of and installed the ones on the machine.
//
// Grok is withheld beside a companion: it loads the instruction, skill and
// hook files its companions realize, so leaving it out loses the least.
// Antigravity is withheld when only the machine shows it: it loads package
// skills only with sharedSkills and package rules only through a codex or
// claude-code host without cursor, and setup writes none of that layout.
func CompatibleDefault(project, installed []string) (selected, withheld []string) {
	detected := Union(project, installed)
	for _, agent := range detected {
		if agent == "grok" && Conflicts(agent, detected) || agent == "antigravity" && !slices.Contains(project, agent) {
			withheld = append(withheld, agent)
			continue
		}
		selected = append(selected, agent)
	}
	return selected, withheld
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
