package codex

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func (Adapter) Render(_ context.Context, request adapter.RenderRequest) ([]adapter.Output, error) {
	var outputs []adapter.Output
	var entries []adapter.ConfigEntry
	var windowsHooks bool
	for _, pkg := range adapter.SortedPackages(request.Packages) {
		references, err := adapter.PackageSkillReferences(pkg, ".codex/skills")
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
			nativeRoot := path.Join(".codex/skills", name)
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
			outputs = append(outputs, adapter.GeneratedOutput(path.Join(".codex/scripts", name, adapter.SourceBasename(script.Path)), 0o755, owner, file.Content))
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
			target := codexHookTarget(name, hook.Path)
			outputs = append(outputs, adapter.GeneratedOutput(target, 0o755, owner, file.Content))
			command := codexHookCommand(hook.Event, target, hook.Args)
			timeout := adapter.HookTimeoutSeconds(adapterID, hook.Event)
			value := adapter.TOMLCommandHookValueWithTimeout(nativeToolMatcher(hook.Tool), command, timeout)
			if manifest.SupportsWindowsCodexHook(pkg.Manifest, hook.Event, hook.Path) {
				windowsCommand, err := checkedWindowsHookCommand(pkg.Source, hook.ID, target, hook.Args, timeout)
				if err != nil {
					return nil, err
				}
				windowsHooks = true
				value = windowsHookValue(nativeToolMatcher(hook.Tool), command, windowsCommand, timeout)
			}
			entries = append(entries, adapter.ConfigEntry{
				Owner: owner, Container: []string{"hooks", event}, Kind: adapter.ConfigElement,
				Key: adapter.CanonicalConfigOwnerKey(owner, adapterID, configPath, event), EncodedValue: value,
				Representation: adapter.ConfigEntryTOMLHookTables,
			})
		}
	}
	if windowsHooks {
		outputs = append(outputs, adapter.GeneratedOutput(windowsRuntimePath, 0o755, adapter.WindowsHookTranslatorOwner, adapter.WindowsHookTranslator()))
	}
	if len(entries) != 0 {
		outputs = append(outputs, adapter.GeneratedOutput(".codex/hooks/"+adapter.HookTranslatorBasename, 0o755, adapter.HookTranslatorOwner, adapter.HookTranslator()))
		sort.SliceStable(entries, func(left, right int) bool { return entries[left].Key < entries[right].Key })
		outputs = append(outputs, adapter.Output{Target: configPath, Mode: 0o644, Kind: adapter.OutputConfigMerge, Config: &adapter.ConfigMerge{Format: adapter.ConfigTOML, Entries: entries}})
	}
	sort.SliceStable(outputs, func(left, right int) bool {
		if outputs[left].Target != outputs[right].Target {
			return outputs[left].Target < outputs[right].Target
		}
		return adapter.OutputOwnerKey(outputs[left]) < adapter.OutputOwnerKey(outputs[right])
	})
	return outputs, nil
}

// codexHookCommand resolves the ACR project a Codex command hook belongs to.
// Codex runs command hooks with the session working directory as cwd and PWD
// and exposes no project-root variable to them, so the locator walks from $PWD
// to the nearest agents.yaml, the marker every initialized ACR project carries.
// It runs before the hook, changes no directory, and reads no stdin; a session
// with no marker above its cwd is refused instead of resolved to another
// project.
func codexHookCommand(event manifest.HookEvent, hookPath string, args []string) string {
	failure := adapter.HookFailureCommand(adapterID, event, fmt.Sprintf("ACR hook %s (%s): runtime failure: no agents.yaml above session cwd; Launch inside the ACR project.", hookPath, event))
	locator := "acr_root=$PWD\n" +
		"while [ ! -f \"$acr_root/agents.yaml\" ]; do\n" +
		"  if [ \"$acr_root\" = / ]; then\n" +
		failure + "\n" +
		"  fi\n" +
		"  acr_root=${acr_root%/*}\n" +
		"  if [ -z \"$acr_root\" ]; then acr_root=/; fi\n" +
		"done\n"

	return locator + adapter.TranslatedHookCommand("\"$acr_root/.codex/hooks/"+adapter.HookTranslatorBasename+"\"", adapterID, event, hookPath, args)
}

// nativeToolMatcher spells a hook's tool restriction as the Codex hook tool
// name, which shell and unified exec calls share:
// https://learn.chatgpt.com/docs/hooks#matcher-patterns
func nativeToolMatcher(tool string) string {
	if tool == manifest.HookToolShell {
		return "Bash"
	}
	return ""
}
