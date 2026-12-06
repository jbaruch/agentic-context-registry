$ErrorActionPreference = 'Stop'
$raw = [Console]::In.ReadToEnd()
$event = ConvertFrom-Json -InputObject $raw
$expected = @('two words', '~/literal', '#literal', '$env:TEMP')
if ($event.tool_input.extended_args) {
    $expected += @('', '-switch', 'a"b', 'a''b', 'trail\', 'x; $(throw "not code")', [string][char]0x96EA, "a`nb")
    if (-not $raw.EndsWith("`r`n")) {
        [Console]::Error.WriteLine('fixture did not receive the original stdin')
        exit 3
    }
}
if ($args.Count -ne $expected.Count) {
    [Console]::Error.WriteLine('fixture received the wrong number of arguments')
    exit 3
}
for ($i = 0; $i -lt $expected.Count; $i++) {
    if ($args[$i] -cne $expected[$i]) {
        [Console]::Error.WriteLine("fixture argument $i did not arrive literally")
        exit 3
    }
}
if (-not $env:CLAUDE_PROJECT_DIR -or
    (Get-Location).ProviderPath -ne $env:CLAUDE_PROJECT_DIR -or
    -not (Test-Path -LiteralPath (Join-Path $env:CLAUDE_PROJECT_DIR 'agents.yaml') -PathType Leaf)) {
    [Console]::Error.WriteLine('fixture received the wrong project root')
    exit 3
}
if ($event.hook_event_name -cne 'PreToolUse') {
    [Console]::Error.WriteLine('fixture received the wrong hook event')
    exit 3
}
if ($event.tool_input.command -ceq 'deny-fixture') {
    [Console]::Error.WriteLine('windows fixture denied this call')
    exit 2
}
if ($event.tool_input.command -ceq 'json-deny-fixture') {
    [Console]::Out.WriteLine('{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"structured fixture denial"}}')
    exit 0
}
if ($event.tool_input.command -ceq 'timeout-fixture') {
    [Console]::Out.WriteLine('{"continue":true}')
    [Console]::Error.WriteLine('discard-this-partial-diagnostic')
    [IO.File]::WriteAllText((Join-Path $env:CLAUDE_PROJECT_DIR 'watchdog-started'), 'ready')
    Start-Sleep -Seconds 120
}
[Console]::Out.WriteLine('{}')
