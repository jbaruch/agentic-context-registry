package cursor

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// artifacts lists the package rules and skills Cursor writes natively, in
// ID order.
func (candidate Adapter) artifacts(pkg adapter.Package) ([]manifest.RuleArtifact, []manifest.SkillArtifact) {
	var rules []manifest.RuleArtifact
	if !candidate.RootRules {
		rules = sortedRules(pkg.Manifest.Artifacts.Rules)
	}
	var skills []manifest.SkillArtifact
	if candidate.SkillsRoot() == SkillsRoot {
		skills = append(skills, pkg.Manifest.Artifacts.Skills...)
		sort.SliceStable(skills, func(left, right int) bool { return skills[left].ID < skills[right].ID })
	}
	return rules, skills
}

func (candidate Adapter) Render(_ context.Context, request adapter.RenderRequest) ([]adapter.Output, error) {
	var outputs []adapter.Output
	var entries []adapter.ConfigEntry
	for _, pkg := range adapter.SortedPackages(request.Packages) {
		references, err := adapter.PackageSkillReferences(pkg, candidate.SkillsRoot())
		if err != nil {
			return nil, err
		}
		rules, skills := candidate.artifacts(pkg)
		for _, rule := range rules {
			name, err := adapter.NativeArtifactFilename(pkg.Source, rule.ID, ".mdc")
			if err != nil {
				return nil, err
			}
			file, err := adapter.ReadPackageFile(pkg, rule.Path)
			if err != nil {
				return nil, fmt.Errorf("read rule %q from %s: %w", rule.ID, pkg.Source, err)
			}
			body, err := adapter.StripLeadingFrontmatter(file.Content)
			if err != nil {
				return nil, fmt.Errorf("rule %q from %s: %w", rule.ID, pkg.Source, err)
			}
			content, err := cursorRuleContent(rule.Activation, adapter.RebaseMarkdownReferences(body, references))
			if err != nil {
				return nil, fmt.Errorf("rule %q from %s: %w", rule.ID, pkg.Source, err)
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: rule.ID, SourcePath: rule.Path, Kind: adapter.ArtifactRule}
			outputs = append(outputs, adapter.GeneratedOutput(path.Join(".cursor/rules", name), 0o644, owner, content))
		}
		for _, skill := range skills {
			name, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return nil, err
			}
			files, err := adapter.ReadPackageTree(pkg, skill.Path)
			if err != nil {
				return nil, fmt.Errorf("read skill %q from %s: %w", skill.ID, pkg.Source, err)
			}
			nativeRoot := path.Join(".cursor/skills", name)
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
			outputs = append(outputs, adapter.GeneratedOutput(path.Join(".cursor/scripts", name, adapter.SourceBasename(script.Path)), 0o755, owner, file.Content))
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
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
			target := path.Join(".cursor/hooks", name, adapter.SourceBasename(hook.Path))
			outputs = append(outputs, adapter.GeneratedOutput(target, 0o755, owner, file.Content))
			encoded, err := json.Marshal(cursorCommandHook{Matcher: adapter.HookToolMatcher(adapterID, hook.Tool), Command: candidate.HookCommand(owner, target, hook.Args), Timeout: adapter.HookTimeoutSeconds(adapterID, hook.Event), FailClosed: hook.Event == manifest.HookPreToolUse || hook.Event == manifest.HookUserPromptSubmit})
			if err != nil {
				return nil, fmt.Errorf("encode hook %q: %w", hook.ID, err)
			}
			entries = append(entries, adapter.ConfigEntry{
				Owner: owner, Container: []string{"hooks", event}, Kind: adapter.ConfigElement,
				Key: adapter.CanonicalConfigOwnerKey(owner, adapterID, hooksPath, event), EncodedValue: encoded,
			})
		}
	}
	if planHasOwner(request.Plan, versionOwner) {
		entries = append(entries, adapter.ConfigEntry{Owner: versionOwner, Kind: adapter.ConfigField, Key: "version", EncodedValue: []byte("1")})
	}
	if len(entries) != 0 {
		outputs = append(outputs, adapter.GeneratedOutput(".cursor/hooks/"+adapter.HookTranslatorBasename, 0o755, adapter.HookTranslatorOwner, adapter.HookTranslator()))
		sort.SliceStable(entries, func(left, right int) bool {
			return adapter.CanonicalEntryKey(entries[left].Container, entries[left].Kind, entries[left].Key) <
				adapter.CanonicalEntryKey(entries[right].Container, entries[right].Kind, entries[right].Key)
		})
		outputs = append(outputs, adapter.Output{Target: hooksPath, Mode: 0o644, Kind: adapter.OutputConfigMerge, Config: &adapter.ConfigMerge{Format: adapter.ConfigJSON, Entries: entries}})
	}
	sort.SliceStable(outputs, func(left, right int) bool {
		if outputs[left].Target != outputs[right].Target {
			return outputs[left].Target < outputs[right].Target
		}
		return adapter.OutputOwnerKey(outputs[left]) < adapter.OutputOwnerKey(outputs[right])
	})
	return outputs, nil
}

func cursorRuleContent(activation manifest.RuleActivation, body []byte) ([]byte, error) {
	var header string
	switch activation.Mode {
	case manifest.ActivationAlways:
		header = "---\nalwaysApply: true\n---\n"
	case manifest.ActivationPaths:
		quoted := make([]string, len(activation.Paths))
		for index, value := range activation.Paths {
			quoted[index] = strconv.Quote(value)
		}
		header = "---\nglobs: [" + strings.Join(quoted, ", ") + "]\nalwaysApply: false\n---\n"
	default:
		return nil, adapter.NativeError(adapter.CodeMalformedFrontmatter, "unsupported activation mode %q", activation.Mode)
	}
	return append([]byte(header), body...), nil
}

// HookCommand renders the translated invocation and its host guards.
func (candidate Adapter) HookCommand(owner adapter.OwnerRef, target string, args []string) string {
	command := adapter.TranslatedHookCommand(".cursor/hooks/"+adapter.HookTranslatorBasename, adapterID, owner.Event, target, args)
	return adapter.GuardHookCommand(adapterID, command, owner, candidate.StandDown, candidate.FreshnessStandDown)
}

type cursorCommandHook struct {
	Matcher    string `json:"matcher,omitempty"`
	Command    string `json:"command"`
	Timeout    int    `json:"timeout"`
	FailClosed bool   `json:"failClosed,omitempty"`
}

func planHasOwner(plan adapter.NativePlan, owner adapter.OwnerRef) bool {
	for _, item := range plan.Items {
		if item.Owner == owner {
			return true
		}
	}
	return false
}
