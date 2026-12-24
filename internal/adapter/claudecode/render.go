package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func (candidate Adapter) Render(_ context.Context, request adapter.RenderRequest) ([]adapter.Output, error) {
	var outputs []adapter.Output
	var entries []adapter.ConfigEntry
	for _, pkg := range adapter.SortedPackages(request.Packages) {
		references, err := adapter.PackageSkillReferences(pkg, ".claude/skills")
		if err != nil {
			return nil, err
		}
		skills := append([]manifest.SkillArtifact(nil), pkg.Manifest.Artifacts.Skills...)
		sort.SliceStable(skills, func(left, right int) bool { return skills[left].ID < skills[right].ID })
		for _, skill := range skills {
			name, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return nil, err
			}
			files, err := adapter.ReadPackageTree(pkg, skill.Path)
			if err != nil {
				return nil, fmt.Errorf("read skill %q from %s: %w", skill.ID, pkg.Source, err)
			}
			nativeRoot := path.Join(".claude/skills", name)
			for _, file := range files {
				relative := strings.TrimPrefix(strings.TrimPrefix(file.Path, skill.Path), "/")
				mode := fs.FileMode(0o644)
				if file.Mode.Perm()&0o111 != 0 {
					mode = 0o755
				}
				owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: skill.ID, SourcePath: file.Path, Kind: adapter.ArtifactSkill}
				content := adapter.RebasePackageFileReferences(file, references)
				outputs = append(outputs, adapter.GeneratedOutput(path.Join(nativeRoot, relative), mode, owner, content))
			}
		}
		for _, script := range adapter.SortedScripts(pkg.Manifest.Artifacts.Scripts) {
			name, err := adapter.NativeArtifactName(pkg.Source, script.ID)
			if err != nil {
				return nil, err
			}
			file, err := adapter.ReadPackageFile(pkg, script.Path)
			if err != nil {
				return nil, fmt.Errorf("read script %q from %s: %w", script.ID, pkg.Source, err)
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: script.ID, SourcePath: script.Path, Kind: adapter.ArtifactScript}
			outputs = append(outputs, adapter.GeneratedOutput(path.Join(".claude/scripts", name, adapter.SourceBasename(script.Path)), 0o755, owner, file.Content))
		}
		for _, hook := range adapter.SortedHooks(pkg.Manifest.Artifacts.Hooks) {
			name, err := adapter.NativeArtifactName(pkg.Source, hook.ID)
			if err != nil {
				return nil, err
			}
			file, err := adapter.ReadPackageFile(pkg, hook.Path)
			if err != nil {
				return nil, fmt.Errorf("read hook %q from %s: %w", hook.ID, pkg.Source, err)
			}
			event, ok := nativeEvent(hook.Event)
			if !ok {
				return nil, adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q uses event %q", hook.ID, hook.Event)
			}
			for i, arg := range hook.Args {
				if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
					return nil, diagnostic.WithAdvice(fmt.Errorf("Claude Code hook %q from %s: args[%d] must be valid UTF-8 without NUL", hook.ID, pkg.Source, i), "edit args in agent-plugin.yaml")
				}
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
			target := path.Join(".claude/hooks", name, adapter.SourceBasename(hook.Path))
			outputs = append(outputs, adapter.GeneratedOutput(target, 0o755, owner, file.Content))
			encoded, err := json.Marshal(claudeMatcherGroup{Matcher: adapter.HookToolMatcher(adapterID, hook.Tool), Hooks: []claudeCommandHook{{Type: "command", Command: candidate.projectCommand(owner, target, hook.Args)}}})
			if err != nil {
				return nil, fmt.Errorf("encode hook %q: %w", hook.ID, err)
			}
			entries = append(entries, adapter.ConfigEntry{
				Owner: owner, Container: []string{"hooks", event}, Kind: adapter.ConfigElement,
				Key: adapter.CanonicalConfigOwnerKey(owner, adapterID, settingsPath, event), EncodedValue: encoded,
			})
		}
	}
	if len(entries) != 0 {
		sort.SliceStable(entries, func(left, right int) bool { return entries[left].Key < entries[right].Key })
		outputs = append(outputs, adapter.Output{Target: settingsPath, Mode: 0o644, Kind: adapter.OutputConfigMerge, Config: &adapter.ConfigMerge{Format: adapter.ConfigJSON, Entries: entries}})
	}
	sort.SliceStable(outputs, func(left, right int) bool {
		if outputs[left].Target != outputs[right].Target {
			return outputs[left].Target < outputs[right].Target
		}
		return adapter.OutputOwnerKey(outputs[left]) < adapter.OutputOwnerKey(outputs[right])
	})
	return outputs, nil
}

type claudeMatcherGroup struct {
	Matcher string              `json:"matcher,omitempty"`
	Hooks   []claudeCommandHook `json:"hooks"`
}

type claudeCommandHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

// Claude supplies its project directory. Copilot runs imported hooks from the
// repository root, where the shell's working directory anchors the hook.
//
// Grok writes no native freshness advisory and shows Claude Code's instead.
func (candidate Adapter) projectCommand(owner adapter.OwnerRef, target string, args []string) string {
	hosts := candidate.StandDown
	if adapter.IsBuiltinFreshnessHook(owner.Source, owner.ArtifactID, owner.SourcePath) {
		hosts = slices.DeleteFunc(slices.Clone(hosts), func(host string) bool { return host == "grok" })
	}
	var command strings.Builder
	command.WriteString(adapter.HookStandDown(hosts))
	command.WriteString(adapter.ClaudeHookProjectPrefix)
	command.WriteString(adapter.SingleQuote(target))
	for _, arg := range args {
		command.WriteByte(' ')
		command.WriteString(adapter.SingleQuote(arg))
	}
	return command.String()
}
