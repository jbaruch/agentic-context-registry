// Package cli defines the acr command-line contract and dispatch boundary.
package cli

import (
	"context"
	"errors"
	"os"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Command identifies a top-level acr command.
type Command string

const (
	CommandInit               Command = "init"
	CommandInstall            Command = "install"
	CommandRealize            Command = "realize"
	CommandVerify             Command = "verify"
	CommandList               Command = "list"
	CommandOutdated           Command = "outdated"
	CommandFreshness          Command = "freshness"
	CommandUpdate             Command = "update"
	CommandResume             Command = "resume"
	CommandUninstall          Command = "uninstall"
	CommandCheck              Command = "check"
	CommandValidate           Command = "validate"
	CommandSkill              Command = "skill"
	CommandLint               Command = "lint"
	CommandEval               Command = "eval"
	CommandReview             Command = "review"
	CommandPublish            Command = "publish"
	CommandMigrate            Command = "migrate"
	CommandPrepareExclusion   Command = "prepare-exclusion"
	CommandReconcileExclusion Command = "reconcile-exclusion"
)

// OutputFormat selects human-readable or machine-readable output.
type OutputFormat string

const (
	OutputText OutputFormat = "text"
	OutputJSON OutputFormat = "json"
)

// DowngradeChoice records how an install below the locked release resolves.
type DowngradeChoice string

const (
	// DowngradeUnset leaves the choice to the caller, which must supply one
	// before a latest declaration may be downgraded.
	DowngradeUnset DowngradeChoice = ""
	// DowngradeHold keeps requesting latest behind a rollback barrier.
	DowngradeHold DowngradeChoice = "hold"
	// DowngradePin replaces latest with a permanent pin.
	DowngradePin DowngradeChoice = "pin"
)

// FreshnessPolicy controls project session-start update behavior.
type FreshnessPolicy string

const (
	FreshnessOutdated FreshnessPolicy = "outdated"
	FreshnessInstall  FreshnessPolicy = "install"
	FreshnessNone     FreshnessPolicy = "none"
)

// Invocation is the parsed, shell-independent command contract passed to the
// application layer.
type Invocation struct {
	explicitDefaultProject bool
	explicitDefaultRepeats bool
	// Progress streams human status to an interactive terminal before a long operation.
	Progress              func(string) error
	Command               Command
	Subcommand            string
	ProjectDirectory      string
	Output                OutputFormat
	DryRun                bool
	LockOnly              bool
	Track                 bool
	SharedSkills          bool
	NonInteractive        bool
	Agents                []string
	Freshness             FreshnessPolicy
	FreshnessExplicit     bool
	Source                string
	LocalPath             string
	RequestedVersion      string
	Downgrade             DowngradeChoice
	Reconcile             bool
	IfMissing             bool
	ValidationPath        string
	SkillProject          bool
	SkillForce            bool
	SkillReplaceEdited    bool
	SkillReference        bool
	SkillPath             string
	SkillPackageRoot      string
	SkillMaxLines         int
	EvalSkill             string
	EvalRunner            string
	EvalRepeats           int
	SkillReviewRunner     string
	SkillReviewModel      string
	PublicationPath       string
	Repository            string
	ACROnly               bool
	PackageVersion        string
	ConversionInput       string
	MappingFile           string
	Mappings              []string
	Finalize              bool
	VendorUnmapped        bool
	AcceptReviewedChanges string
	ExclusionFenceHash    string

	// CheckInstallSetup compares the proposal with the transaction's agents.yaml before writing.
	CheckInstallSetup func([]byte, InstallSetup) error `json:"-"`
	// ChooseInstallSetup selects agents after verifying the first package and before committing state.
	ChooseInstallSetup func(PackageContents) (*InstallSetup, error) `json:"-"`
	// AddingInstallAgents requires package preflight even on a lock-only install.
	AddingInstallAgents bool `json:"-"`
	// OfferedAgents stages a selection for preflight. A nil OfferedAgainst expects no agents.yaml.
	OfferedAgents  []string
	OfferedAgainst []byte
}

// SessionMaintenance reports a text command run by the installed session-start
// policy, which exports SESSION_START_MODE to both its maintenance commands.
func (invocation Invocation) SessionMaintenance() bool {
	mode := os.Getenv("SESSION_START_MODE")
	return (mode == "native" || mode == "portable") && invocation.Output != OutputJSON &&
		(invocation.Command == CommandUpdate || invocation.Command == CommandRealize)
}

// AllAgents is the --agent value that stands for every detected agent. It is
// never an adapter ID: the setup application replaces it before any command
// reads Invocation.Agents.
const AllAgents = "all"

// PackageContents identifies the artifact kinds that constrain the agent layout.
type PackageContents struct {
	Rules, Skills, Scripts bool
}

// InstallSetup is the proposed project setup for install.
type InstallSetup struct {
	Agents    []string
	Freshness string
	Track     bool
}

// Result is returned by the application layer for rendering by the CLI.
type Result struct {
	PackageContents *PackageContents // Verified by this invocation, when available.
	LockPolicyPath  string           // Set only when this command wrote the shared lock rule.
	Message         string
	Value           any
	Notices         []Notice
	ExitCode        int
}

// Notice is a non-fatal diagnostic included in the JSON result envelope.
type Notice struct {
	JSONOnly    bool   `json:"-"` // Omit the stderr copy when the result already carries the notice.
	TextMessage string `json:"-"`
	Code        string `json:"code"`
	Message     string `json:"message"`
}

// Application owns domain behavior outside command parsing and rendering.
type Application interface {
	Execute(context.Context, Invocation) (Result, error)
}

// ApplicationFunc adapts a function to Application.
type ApplicationFunc func(context.Context, Invocation) (Result, error)

// Execute calls f with the parsed invocation.
func (f ApplicationFunc) Execute(ctx context.Context, invocation Invocation) (Result, error) {
	return f(ctx, invocation)
}

// Exit codes form the stable process contract for acr.
const (
	ExitSuccess     = 0
	ExitOperational = 1
	ExitUsage       = 2
	ExitChanges     = 3
	ExitConflict    = 4
)

// Machine-readable codes shared by more than one application layer. A code
// used by exactly one package stays a literal there.
const (
	// CodeDowngradeChoiceRequired reports an install that would roll a latest
	// declaration backwards without --hold or --pin.
	CodeDowngradeChoiceRequired = "downgrade_choice_required"
	// CodeDependencyNotDeclared reports a SOURCE argument naming a dependency
	// agents.yaml does not declare.
	CodeDependencyNotDeclared = "dependency_not_declared"
)

// Error carries a machine-readable code and stable process exit code.
type Error struct {
	Combinations any // Per-artifact details for capability refusals.
	ExitCode     int
	Code         string
	Message      string
	Field        string
	Cause        error
	Remedy       string
	TextMessage  string
	hint         string
	recovery     bool
	// Actionable preserves a deterministic refusal's own recovery guidance.
	Actionable bool
}

// NewActionableError preserves a diagnostic that already explains its remedy.
func NewActionableError(err Error) *Error {
	err.Actionable = true
	return &err
}

// Error returns the user-facing diagnostic.
func (e *Error) Error() string {
	return e.Message
}

// Unwrap exposes the underlying cause when one exists.
func (e *Error) Unwrap() error {
	return e.Cause
}

func (e *Error) humanMessage() string {
	if e.TextMessage != "" {
		return e.TextMessage
	}
	return e.Message
}

func commandError(err error) *Error {
	var original *Error
	if !errors.As(err, &original) {
		original = &Error{Message: err.Error(), Cause: err}
	}
	result := *original
	if result.TextMessage == "" && result.Cause != nil {
		cause := result.Cause.Error()
		if result.Message == cause || result.Message == diagnostic.Escape(cause) {
			result.TextMessage = diagnostic.AdviceText(result.Cause)
		}
	}
	if !isFailureExitCode(result.ExitCode) {
		result.ExitCode = ExitOperational
	}
	if result.Code == "" {
		result.Code = "operation_failed"
	}
	if result.Message == "" {
		result.Message = "operation failed"
	}
	result.recovery = !result.Actionable
	return &result
}

func isFailureExitCode(exitCode int) bool {
	switch exitCode {
	case ExitOperational, ExitUsage, ExitChanges, ExitConflict:
		return true
	default:
		return false
	}
}

const issueURL = "https://github.com/jbaruch/agentic-context-registry/issues"
const operationalRecovery = "retry the command, then report the failure at " + issueURL + " if it persists"

func recoveryGuidance(exitCode int) string {
	switch exitCode {
	case ExitUsage:
		return "review the command usage and retry"
	case ExitChanges:
		return "apply the reported changes, then retry the command"
	case ExitConflict:
		return "resolve the conflicting managed content, then retry the command"
	default:
		return operationalRecovery
	}
}

// WithMessage formats a diagnostic with producer-specified line breaks.
func (e Error) WithMessage(format string, args ...any) *Error {
	e.Message = diagnostic.Messagef(false, format, args...)
	e.TextMessage = diagnostic.Textf(format, args...)
	return &e
}

func usageError(format string, args ...any) *Error {
	return Error{ExitCode: ExitUsage, Code: "usage", Actionable: true}.WithMessage(format, args...)
}

// UnavailableApplication keeps the command surface executable until domain
// services are wired by their owning implementation issues.
type UnavailableApplication struct{}

// Execute reports that the selected command has not been wired yet.
func (UnavailableApplication) Execute(_ context.Context, invocation Invocation) (Result, error) {
	return Result{}, Error{ExitCode: ExitOperational, Code: "not_implemented", Actionable: true}.WithMessage("%s is not implemented yet\nsee https://github.com/jbaruch/agentic-context-registry/issues for implementation status", invocation.Command)
}
