package codex

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path"
	"strconv"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/nativepath"
)

const windowsRuntimePath = ".codex/hooks/" + adapter.WindowsHookTranslatorBasename

// Leave headroom below CreateProcessW's 32,767 UTF-16 code unit limit for
// Codex's PowerShell executable, flags, quoting, and terminating null.
const maxWindowsHookCommandLength = 30_000

// CheckWindowsHookCommands checks package-derived launchers without rendering
// project outputs. Callers handle platform and manifest compatibility first.
func CheckWindowsHookCommands(source string, value manifest.Manifest) error {
	for _, hook := range adapter.SortedHooks(value.Artifacts.Hooks) {
		if !manifest.SupportsWindowsCodexHook(value, hook.Event, hook.Path) {
			continue
		}
		name, err := adapter.NativeArtifactName(source, hook.ID)
		if err != nil {
			return err
		}
		if _, err := checkedWindowsHookCommand(source, hook.ID, codexHookTarget(name, hook.Path), hook.Args,
			adapter.HookTimeoutSeconds(adapterID, hook.Event)); err != nil {
			return err
		}
	}
	return nil
}

func codexHookTarget(name, sourcePath string) string {
	return path.Join(".codex/hooks", name, adapter.SourceBasename(sourcePath))
}

func checkedWindowsHookCommand(source, id, target string, args []string, timeout int) (string, error) {
	if err := nativepath.Validate(target, "hook target"); err != nil {
		return "", adapter.NativeError(adapter.CodeInvalidNativeEvent,
			"hook %q from %s: %v; rename the hook file and update its package declaration", id, source, err)
	}
	command := windowsHookCommand(target, args, timeout)
	// The launcher and its base64 payload are entirely ASCII.
	if len(command) > maxWindowsHookCommandLength {
		return "", adapter.NativeError(adapter.CodeInvalidNativeEvent,
			"hook %q from %s renders a Windows command of %d characters (maximum %d); shorten the hook path or args, or move argument data into package files",
			id, source, len(command), maxWindowsHookCommandLength)
	}
	return command, nil
}

func windowsHookValue(matcher, command, windowsCommand string, timeout int) []byte {
	return []byte(fmt.Sprintf("{ %shooks = [{ type = \"command\", timeout = %d, command = %s, command_windows = %s }] }",
		adapter.TOMLMatcherMember(matcher), timeout, strconv.Quote(command), strconv.Quote(windowsCommand)))
}

func windowsHookCommand(hookPath string, args []string, timeout int) string {
	// Keep package-controlled values out of PowerShell source and native argv parsing.
	data, _ := json.Marshal(append([]string{hookPath}, args...))
	payload := base64.StdEncoding.EncodeToString(data)
	// Explicit exit preserves status 2 under a PowerShell -Command host.
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
try {
  # Windows PowerShell 5.1 can start at PSHOME when the process cwd contains brackets.
  $root = Get-Item -LiteralPath ([IO.Directory]::GetCurrentDirectory())
  while ($null -ne $root -and -not (Test-Path -LiteralPath (Join-Path $root.FullName 'agents.yaml') -PathType Leaf)) {
    $root = $root.Parent
  }
  if ($null -eq $root) { throw 'no agents.yaml above session cwd; launch inside the ACR project' }
  $runtime = Join-Path $root.FullName '%s'
  if (-not (Test-Path -LiteralPath $runtime -PathType Leaf)) { throw 'translator is missing; restore the realized hook files' }
  $python = Get-Command python.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
  if ($null -eq $python) { throw 'Python >= 3.9 is unavailable; install Python >= 3.9 on the agent PATH' }
  $env:acr_hook_timeout = '%d'
  & $python.Source -I $runtime codex pre-tool-use '%s'
  $status = $LASTEXITCODE
  if ($status -in 0, 2, 130, 143, 149) { exit $status }
  throw 'translator failed; check Python >= 3.9 on the agent PATH and restore the realized hook files'
} catch {
  [Console]::Error.WriteLine('ACR Windows PreToolUse hook: runtime failure: ' + $_.Exception.Message)
  exit 2
}`, windowsRuntimePath, timeout, payload)
}
