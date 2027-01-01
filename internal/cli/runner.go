package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/jbaruch/agentic-context-registry/internal/buildinfo"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Build is the CLI-facing alias for the resolved executable identity.
type Build = buildinfo.Build

const developmentBuildCode = "development_build"

// Runner parses commands, invokes the application boundary, and renders output.
type Runner struct {
	interactive bool
	stdout      io.Writer
	stderr      io.Writer
	app         Application
	build       buildinfo.Build
}

// New returns a command runner using the supplied application boundary.
// A nil application allows help and version but refuses all project commands.
func New(stdout, stderr io.Writer, app Application, build buildinfo.Build) *Runner {
	return &Runner{stdout: stdout, stderr: stderr, app: app, build: build}
}

// WithTerminalProgress enables live progress when stderr is a terminal.
func (r *Runner) WithTerminalProgress(terminal bool) *Runner {
	r.interactive = terminal
	return r
}

// Run executes one acr command and returns its stable process exit code.
func (r *Runner) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return r.renderText(rootHelp())
	}

	switch metaCommandFor(args[0]) {
	case metaHelp:
		return r.runHelp(args[1:])
	case metaVersion:
		return r.runVersion(args[1:])
	}

	command, ok := commandFor(args[0])
	if !ok {
		return r.renderError("", wantsJSON(args[1:]), usageError("unknown command %q\nrun 'acr help' to list available commands", args[0]))
	}
	var original commandLine
	invocation, help, err := parseInvocation(command, args[1:], &original)
	if err != nil {
		return r.renderError(string(command), wantsJSON(args[1:]), commandError(err))
	}
	if help {
		return r.renderText(helpFor(command, original.operands...))
	}
	if command == CommandSkill && invocation.Subcommand == "show" {
		if invocation.SkillReference {
			return r.renderText(SkillCLIReference())
		}
		return r.renderText(BundledSkill(r.build.Version))
	}
	if r.app == nil {
		return r.renderError(string(command), invocation.Output == OutputJSON, Error{ExitCode: ExitOperational, Code: "not_implemented"}.WithMessage("project commands are not available in this build\nrun this command on a supported Unix host"))
	}

	if command != CommandSkill {
		root, err := os.OpenRoot(invocation.ProjectDirectory + string(os.PathSeparator) + ".")
		if err == nil {
			err = root.Close()
		}
		if err == nil && command == CommandReview {
			// Review cleans ".." before following symlinks for both single and project runs.
			original.project, err = filepath.Abs(original.project)
		}
		if err == nil && !filepath.IsAbs(original.project) {
			var cwd string
			cwd, err = os.Getwd()
			if err == nil {
				// Local "../" paths join the caller's spelling, so keep it. Drop ".."
				// only where that names the same directory, so a printed command
				// still works after the caller's own directory is removed.
				joined := cwd + string(os.PathSeparator) + original.project
				original.project = joined
				var selected os.FileInfo
				if selected, err = os.Stat(joined); err == nil {
					if cleaned, cleanErr := os.Stat(filepath.Clean(joined)); cleanErr == nil && os.SameFile(selected, cleaned) {
						original.project = filepath.Clean(joined)
					}
				}
			}
		}
		if err != nil {
			const fix = "restore directory access or verify --project"
			return r.renderError(string(command), invocation.Output == OutputJSON, &Error{
				ExitCode: ExitOperational, Code: "project_access_failed", Cause: err, recovery: invocation.Output != OutputJSON,
				Message:     fmt.Sprintf("validate project directory in project %q; %s, then retry: %v", invocation.ProjectDirectory, fix, err),
				TextMessage: fmt.Sprintf("validate project directory: %v\n%s", diagnostic.Escape(err.Error()), fix),
			})
		}
	}

	interactiveText := r.interactive && invocation.Output != OutputJSON && !invocation.NonInteractive
	if command == CommandReview && interactiveText {
		invocation.Progress = func(line string) error {
			_, err := writeAll(r.stderr, []byte(line+"\n"))
			return err
		}
	}
	if interactiveText {
		original.wait = sync.OnceValue(func() error {
			_, err := writeAll(r.stderr, []byte("Waiting for another ACR command in this project. Press Ctrl-C to stop waiting.\n"))
			return err
		})
	}
	var notices []Notice
	ctx = context.WithValue(ctx, commandLineKey{}, original)
	result, err := r.app.Execute(context.WithValue(ctx, noticeContextKey{}, &notices), invocation)
	result.Notices = append(result.Notices, notices...)
	if r.build.IsDevelopment() && command != CommandFreshness && !invocation.SessionMaintenance() {
		result.Notices = append(result.Notices, Notice{
			Code:    developmentBuildCode,
			Message: fmt.Sprintf("Running development build %s.", r.build.Version),
		})
	}
	jsonOutput := invocation.Output == OutputJSON
	if !jsonOutput && r.renderNotices(result.Notices, true) != ExitSuccess {
		return diagnosticWriteFailure(err)
	}
	if err != nil {
		failure := installSourceError(invocation, err)
		if retry := errorRecoveryCommand(err, invocation.ProjectDirectory, invocation.Agents); retry != "" {
			failure.TextMessage = failure.humanMessage() + "\n" + diagnostic.Escape(retry)
			failure.Message += "; " + retry
			failure.recovery = false
		}
		return r.renderApplicationError(string(command), jsonOutput, result, failure)
	}
	exitCode := result.ExitCode
	if exitCode != ExitSuccess && !isFailureExitCode(exitCode) {
		exitCode = ExitOperational
	}
	if jsonOutput {
		if rendered := r.renderJSONResult(string(command), result, exitCode == ExitSuccess); rendered != ExitSuccess {
			return rendered
		}
		return exitCode
	}
	if result.Message != "" {
		if rendered := r.renderText(result.Message + "\n"); rendered != ExitSuccess {
			return rendered
		}
	}
	return exitCode
}

type noticeContextKey struct{}

// ReportNotice adds a diagnostic from a nested operation to the running
// command's result. It returns false when no CLI runner is collecting notices.
func ReportNotice(ctx context.Context, notice Notice) bool {
	notices, ok := ctx.Value(noticeContextKey{}).(*[]Notice)
	if ok {
		*notices = append(*notices, notice)
	}
	return ok
}

// NoticeReported reports whether a nested operation already reported a notice
// with this code during the running command.
func NoticeReported(ctx context.Context, code string) bool {
	notices, _ := ctx.Value(noticeContextKey{}).(*[]Notice)
	return notices != nil && slices.ContainsFunc(*notices, func(notice Notice) bool { return notice.Code == code })
}

// installSourceError enriches only the refusal of the supplied bare source.
// The application still owns classification, validation, exit code and cause.
func installSourceError(invocation Invocation, err error) *Error {
	commandErr := commandError(err)
	if invocation.Command != CommandInstall || invocation.Source == "" || strings.ContainsAny(invocation.Source, ":/\\") {
		return commandErr
	}
	var invalid interface{ InvalidSource() string }
	if errors.As(err, &invalid) && invalid.InvalidSource() == invocation.Source {
		commandErr.Message = fmt.Sprintf("%s is not a source. Use owner/repository (for example jbaruch/coding-policy) or %s for a local directory", DiagnosticToken(invocation.Source), DiagnosticToken("./"+invocation.Source))
		commandErr.TextMessage, commandErr.recovery = commandErr.Message, false
	}
	return commandErr
}

func (r *Runner) runHelp(args []string) int {
	if len(args) == 0 {
		return r.renderText(rootHelp())
	}
	if len(args) == 2 && acceptsSubcommand(commandSpecs[Command(args[0])], args[1]) {
		return r.renderText(helpFor(Command(args[0]), args[1]))
	}
	if len(args) != 1 {
		return r.renderError("", wantsJSON(args), usageError("usage: acr help [COMMAND] [SUBCOMMAND]"))
	}
	switch metaCommandFor(args[0]) {
	case metaVersion:
		return r.renderText(versionHelp())
	case metaHelp:
		return r.renderText(helpCommandHelp())
	}
	command, ok := commandFor(args[0])
	if !ok {
		return r.renderError("", wantsJSON(args), usageError("unknown command %q\nrun 'acr help' to list available commands", args[0]))
	}
	return r.renderText(helpFor(command))
}

func (r *Runner) runVersion(args []string) int {
	jsonOutput := wantsJSON(args)
	for index, argument := range args {
		switch argument {
		case "--json":
		case "--":
			if index+1 < len(args) {
				return r.renderError("version", jsonOutput, usageError("usage: acr version [--json]"))
			}
		case "--help", "-h":
			return r.renderText(versionHelp())
		default:
			return r.renderError("version", jsonOutput, usageError("unknown flag or argument %q for version\nrun 'acr version --help' for supported options", argument))
		}
	}
	if jsonOutput {
		return r.renderJSONResult("version", Result{Value: r.build}, true)
	}
	return r.renderText(r.build.String() + "\n")
}

func (r *Runner) renderText(output string) int {
	if _, err := writeAll(r.stdout, []byte(output)); err != nil {
		diagnostic := fmt.Sprintf("acr: write output: %v\nverify stdout is writable and retry the command.\n", err)
		_, _ = writeAll(r.stderr, []byte(diagnostic))
		return ExitOperational
	}
	return ExitSuccess
}

func (r *Runner) renderJSONResult(command string, result Result, ok bool) int {
	value := result.jsonValue()
	envelope := struct {
		OK      bool   `json:"ok"`
		Command string `json:"command"`
		Result  any    `json:"result,omitempty"`
	}{
		OK:      ok,
		Command: command,
		Result:  value,
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return r.renderError(command, true, Error{ExitCode: ExitOperational, Code: "json_encoding_failed", Cause: err, Actionable: true}.WithMessage("encode JSON output: %v\nretry without --json, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists", err))
	}
	encoded = append(encoded, '\n')
	if _, err := writeAll(r.stdout, encoded); err != nil {
		return r.renderError(command, true, Error{ExitCode: ExitOperational, Code: "output_failed", Cause: err, Actionable: true}.WithMessage("write JSON output: %v\nverify stdout is writable and retry the command", err))
	}
	return r.renderNotices(result.Notices, false)
}

type resultEnvelope Result

func (result Result) jsonValue() any {
	if len(result.Notices) == 0 && result.LockPolicyPath == "" {
		return result.Value
	}
	return resultEnvelope(result)
}

func (envelope resultEnvelope) MarshalJSON() ([]byte, error) {
	encoded, err := json.Marshal(envelope.Value)
	if err != nil {
		return nil, err
	}
	object := make(map[string]any)
	if encoded[0] == '{' {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			return nil, fmt.Errorf("decode JSON result object: %w", err)
		}
		for key, value := range fields {
			object[key] = value
		}
	} else if envelope.Value != nil {
		object["value"] = json.RawMessage(encoded)
	}
	if len(envelope.Notices) != 0 {
		object["notices"] = envelope.Notices
	}
	if envelope.LockPolicyPath != "" {
		object["changed"] = true
		object["lockPolicyPath"] = envelope.LockPolicyPath
	}
	return json.Marshal(object)
}

func (r *Runner) renderNotices(notices []Notice, human bool) int {
	for _, notice := range notices {
		if !human && notice.JSONOnly {
			continue
		}
		message := notice.Message
		if human && notice.TextMessage != "" {
			message = notice.TextMessage
		}
		line := notice.Code + ": " + message
		if _, err := writeAll(r.stderr, []byte(line+"\n")); err != nil {
			return ExitOperational
		}
	}
	return ExitSuccess
}

func (r *Runner) renderError(command string, jsonOutput bool, err *Error) int {
	return r.renderApplicationError(command, jsonOutput, Result{}, err)
}

func (r *Runner) renderApplicationError(command string, jsonOutput bool, result Result, err *Error) int {
	separator, message := "; ", err.Message
	if !jsonOutput {
		separator, message = "\n", err.humanMessage()
	}
	if err.recovery {
		advice := recoveryGuidance(err.ExitCode)
		if !jsonOutput && err.ExitCode == ExitOperational {
			advice = "retry the command.\nReport persistent failures at " + issueURL
		}
		message += separator + advice
	}
	if jsonOutput {
		envelope := struct {
			OK      bool   `json:"ok"`
			Command string `json:"command,omitempty"`
			Result  any    `json:"result,omitempty"`
			Error   struct {
				Code         string `json:"code"`
				Message      string `json:"message"`
				Field        string `json:"field,omitempty"`
				Remedy       string `json:"remedy,omitempty"`
				Combinations any    `json:"combinations,omitempty"`
			} `json:"error"`
		}{
			OK:      false,
			Command: command,
			Result:  result.jsonValue(),
		}
		envelope.Error.Code = err.Code
		envelope.Error.Message = message
		envelope.Error.Field = err.Field
		envelope.Error.Remedy = err.Remedy
		envelope.Error.Combinations = err.Combinations
		var encoded bytes.Buffer
		encoder := json.NewEncoder(&encoded)
		encoder.SetEscapeHTML(false)
		if encodeErr := encoder.Encode(envelope); encodeErr != nil {
			return ExitOperational
		}
		if _, writeErr := writeAll(r.stderr, encoded.Bytes()); writeErr != nil {
			return ExitOperational
		}
		return err.ExitCode
	}
	prefix := "acr"
	if command != "" {
		prefix += " " + command
	}
	diagnostic := prefix + ": " + message + "\n"
	if result.Message != "" {
		diagnostic += result.Message
		if !strings.HasSuffix(diagnostic, "\n") {
			diagnostic += "\n"
		}
	}
	if _, writeErr := writeAll(r.stderr, []byte(diagnostic)); writeErr != nil {
		return diagnosticWriteFailure(err)
	}
	return err.ExitCode
}

// Losing the terminal can both cancel setup and prevent its final diagnostic.
func diagnosticWriteFailure(err error) int {
	var cancelled *Error
	if errors.As(err, &cancelled) && cancelled.Code == "setup_cancelled" {
		return cancelled.ExitCode
	}
	return ExitOperational
}

func writeAll(writer io.Writer, data []byte) (int, error) {
	total := 0
	for total < len(data) {
		written, err := writer.Write(data[total:])
		total += written
		if err != nil {
			return total, err
		}
		if written == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func wantsJSON(args []string) bool {
	for _, argument := range args {
		if argument == "--" {
			break
		}
		if argument == "--json" {
			return true
		}
	}
	return false
}

const installPreview = "acr install jbaruch/coding-policy --dry-run"

func rootHelp() string {
	var builder strings.Builder
	builder.WriteString("acr is the Agentic Context Registry CLI.\n\n")
	builder.WriteString("Usage:\n  acr COMMAND [OPTIONS]\n\nStart a project:\n")
	for _, command := range dispatchableCommands() {
		switch command {
		case CommandCheck:
			builder.WriteString("\nCheck and generate files:\n")
		case CommandList:
			builder.WriteString("\nManage packages:\n")
		case CommandValidate:
			builder.WriteString("\nDevelop and publish:\n")
		case CommandPrepareExclusion:
			builder.WriteString("\nRecovery:\n")
		}
		spec := commandSpecs[command]
		fmt.Fprintf(&builder, "  %-19s %s\n", command, spec.summary)
	}
	builder.WriteString("\nExample:\n  " + installPreview + "\n")
	builder.WriteString("\nAbout acr:\n")
	for _, meta := range metaCommandOrder {
		fmt.Fprintf(&builder, "  %-19s %s\n", meta.name, meta.summary)
	}
	builder.WriteString("\nRun 'acr help COMMAND' for command-specific options.\n")
	return builder.String()
}

// metaCommandSpec describes a command that reads no project state. The Runner
// dispatches these before the registry, and their names, aliases and usage
// come from here rather than from a literal in each caller.
type metaCommandSpec struct {
	name    string
	aliases []string
	summary string
	usage   string
}

const (
	metaNone    = ""
	metaVersion = "version"
	metaHelp    = "help"
)

var metaCommandOrder = []metaCommandSpec{
	{name: metaVersion, aliases: []string{"--version", "-v"}, summary: "Print the acr version", usage: "acr version [--json]"},
	{name: metaHelp, aliases: []string{"--help", "-h"}, summary: "Show help for a command", usage: "acr help [COMMAND] [SUBCOMMAND]"},
}

// metaCommandFor returns the meta command one argument selects, by name or by
// alias, and metaNone when the argument selects none.
func metaCommandFor(value string) string {
	for _, meta := range metaCommandOrder {
		if value == meta.name {
			return meta.name
		}
		for _, alias := range meta.aliases {
			if value == alias {
				return meta.name
			}
		}
	}
	return metaNone
}

func metaUsage(name string) string {
	for _, meta := range metaCommandOrder {
		if meta.name == name {
			return meta.usage
		}
	}
	return ""
}

func versionHelp() string {
	return "Usage:\n  " + metaUsage(metaVersion) + "\n"
}

func helpCommandHelp() string {
	return "Usage:\n  " + metaUsage(metaHelp) + "\n\nShow root or command-specific help.\n"
}
