package migrateapp

import (
	"errors"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type migrationArgs []string

type migrationStep int

const (
	retryMigration migrationStep = iota
	previewFinalization
	applyCoexistence
	vendorCoexistence
	reviewFinalization
	dropAcceptance
)

// CLI values beginning with "-" must be inline, so a standalone flag
// cannot be another option's operand. Keep every other word in its position.
func (args migrationArgs) command(step migrationStep) string {
	if len(args) == 0 {
		// Service callers have no CLI argv to replay.
		if step == previewFinalization || step == reviewFinalization {
			return "the original finalization command with --dry-run"
		}
		return "the original migration command"
	}
	argv := []string{"acr", "migrate"}
	end := slices.Index(args, "--")
	if end < 0 {
		end = len(args)
	}
	apply := step == applyCoexistence || step == vendorCoexistence
	review := step == reviewFinalization || step == dropAcceptance
	for i := 0; i < end; i++ {
		arg := args[i]
		if apply || review {
			key, _, inline := strings.Cut(arg, "=")
			switch key {
			case "--finalize", "--dry-run":
				if apply {
					continue
				}
			case "--accept-reviewed-changes":
				if !inline {
					i++
				}
				continue
			}
		}
		argv = append(argv, arg)
	}
	if (step == previewFinalization || step == reviewFinalization) && !slices.Contains(argv, "--dry-run") {
		argv = append(argv, "--dry-run")
	}
	if step == vendorCoexistence && !slices.Contains(argv, "--vendor-unmapped") {
		argv = append(argv, "--vendor-unmapped")
	}
	return diagnostic.ShellCommand(append(argv, args[end:]...)...)
}

// Only the fixed closing instruction in a structured remedy is a retry.
// Never interpret commands or options in a path, cause or upstream message.
func (args migrationArgs) recovery(err error) error {
	var failure *Error
	if len(args) == 0 || !errors.As(err, &failure) || !strings.HasSuffix(failure.Remedy, retryAdvice) {
		return err
	}
	retry := "rerun " + args.command(retryMigration)
	render := func(message string) string {
		return strings.TrimSuffix(message, retryAdvice) + retry
	}
	result := *failure
	result.TextMessage = render(failure.TextMessage)
	result.Message = render(failure.Message)
	result.Remedy = render(failure.Remedy)
	result.Cause = err
	return &result
}
