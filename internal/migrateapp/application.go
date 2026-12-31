package migrateapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshnessapp"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
	"github.com/jbaruch/agentic-context-registry/internal/publishapp"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

// Application adds Tessl inventory and producer conversion to the shipped publish,
// freshness, realization, and dependency commands.
type Application struct {
	service  *Service
	fallback cli.Application
}

// NewApplication constructs the complete shipped application boundary.
// Freshness options travel down the fallback chain untouched; migration
// interprets none of them itself.
func NewApplication(client dependency.Remote, version string, freshnessOptions ...freshnessapp.Option) *Application {
	service := NewService()
	if client != nil {
		service = newService(client)
	}
	return &Application{service: service, fallback: publishapp.NewApplication(client, version, freshnessOptions...)}
}

// Execute dispatches Tessl migration commands and preserves the shared CLI contract.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	if invocation.Command != cli.CommandMigrate {
		return application.fallback.Execute(ctx, invocation)
	}
	if invocation.Subcommand == "tessl-plugin" {
		packageRoot := invocation.PublicationPath
		if packageRoot == "" {
			packageRoot = "."
		}
		if !filepath.IsAbs(packageRoot) {
			projectRoot, err := filepath.Abs(invocation.ProjectDirectory)
			if err != nil {
				return cli.Result{}, migrateError(err)
			}
			// Resolve the base without cleaning the positional path: clean
			// conversion must still see and refuse its original .. components.
			packageRoot = projectRoot + string(filepath.Separator) + packageRoot
		}
		if invocation.ACROnly {
			input := invocation.ConversionInput
			if input != "" && !filepath.IsAbs(input) {
				input = filepath.Join(invocation.ProjectDirectory, input)
			}
			report, err := application.service.ConvertClean(ctx, producerconvert.Options{
				PackageRoot: packageRoot, Repository: invocation.Repository, PackageVersion: invocation.PackageVersion,
				ConversionInput: input, DryRun: invocation.DryRun,
			})
			result := cli.Result{Value: report, Message: producerconvert.FormatText(report)}
			if err != nil {
				if report.Current && report.Wrote && invocation.Output != cli.OutputJSON {
					// Only a committed receipt upgrade sets both flags. In text, keep
					// that outcome and replace the generic retry advice.
					result.Message += "If the transaction claim remains, inspect it and verify the receipt and converted output before retrying.\n"
					failure := migrateError(err)
					failure.Actionable = true
					return result, failure
				}
				if len(report.Blockers) == 0 {
					result.Message = ""
				}
				var incomplete *producerconvert.IncompleteRollbackError
				if errors.As(err, &incomplete) {
					failure := migrateError(incomplete.Cause)
					var refusal *producerconvert.Error
					if errors.As(incomplete.Cause, &refusal) {
						failure.Code, failure.Field = refusal.Code, refusal.Path
					}
					where := failure.Code
					if failure.Field != "" {
						where += fmt.Sprintf(" at %q", failure.Field)
					}
					failure.Message = fmt.Sprintf("conversion failed (%s). Rollback incomplete for %q. Backups retained in %q. Preserve concurrent edits and verify recovery before retrying",
						where, incomplete.AffectedOutputs, incomplete.BackupDirectory)
					failure.Cause = err
					return result, cli.NewActionableError(*failure)
				}
				var refusal *producerconvert.Error
				if errors.As(err, &refusal) {
					failure := cli.Error{ExitCode: cli.ExitOperational, Code: refusal.Code, Field: refusal.Path, TextMessage: refusal.TextReason, Message: refusal.Reason, Cause: err}
					if refusal.InputField != "" {
						failure.Message = refusal.Error()
						if refusal.TextReason != "" {
							location := diagnostic.Escape(refusal.Path)
							if refusal.Path != refusal.InputField {
								location += " (" + diagnostic.Escape(refusal.InputField) + ")"
							}
							failure.TextMessage = location + ": " + refusal.TextReason
						}
						return result, cli.NewActionableError(failure)
					}
					if recorded := refusal.RecordedOptions; recorded.Repository != "" && invocation.Output != cli.OutputJSON {
						invocation.Repository, invocation.PackageVersion = recorded.Repository, recorded.PackageVersion
						failure.TextMessage += diagnostic.Textf("\nTo check the original conversion, run\n%s\nFor a different repository, start from a copy of the original Tessl package.", invocation.AuthorCommand())
						return result, cli.NewActionableError(failure)
					}
					if refusal.Code == "unsupported_semantic_conversion" {
						return result, cli.NewActionableError(failure)
					}
					return result, &failure
				}
				result.Message = ""
				return result, migrateError(err)
			}
			return result, nil
		}
		report, err := application.service.Convert(ctx, tesslplugin.Options{
			PackageRoot: packageRoot,
			Repository:  invocation.Repository,
			DryRun:      invocation.DryRun,
		})
		if err != nil {
			if input, ok := err.(*tesslplugin.InputError); ok {
				return cli.Result{}, cli.NewActionableError(cli.Error{
					ExitCode:    cli.ExitOperational,
					Code:        input.Code,
					Message:     diagnostic.Escape(input.Error()) + "; " + input.Remedy,
					TextMessage: diagnostic.Escape(input.Error()) + "\n" + input.Remedy,
					Field:       diagnostic.Escape(input.Field),
					Cause:       err,
				})
			}
			result := cli.Result{Message: tesslplugin.FormatFailureText(report)}
			if len(report.Unmapped) != 0 {
				result.Value = report
			}
			failure := migrateError(err)
			if conflict, ok := errors.AsType[*tesslplugin.Error](err); ok && conflict.Code == tesslplugin.CodeManifestConflict && conflict.Backup != "" {
				failure.TextMessage += diagnostic.Textf("\nTo use the conversion and keep your file as %s, run\n%s", conflict.Backup, takeConversionCommand(invocation, conflict.Backup))
			}
			return result, failure
		}
		return cli.Result{Message: tesslplugin.FormatText(report), Value: report}, nil
	}
	// Preserve the inventory-only seam for tests and embedders that explicitly
	// construct the shipped application without a GitHub client.
	if application.service.github == nil {
		if invocation.DryRun {
			report, err := application.service.Inventory(invocation.ProjectDirectory)
			if err != nil {
				return cli.Result{}, migrateCLIError(err)
			}
			return cli.Result{Message: migrate.FormatText(report), Value: report}, nil
		}
		return cli.Result{}, cli.Error{ExitCode: cli.ExitOperational, Code: "not_implemented", Actionable: true}.WithMessage("acr migrate tessl apply is not implemented yet\nrerun with --dry-run to inventory the Tessl installation without writing files, or see https://github.com/jbaruch/agentic-context-registry/issues/2")
	}
	if !invocation.DryRun && !invocation.Finalize {
		if err := realizeapp.CheckMissingLock(invocation.ProjectDirectory); err != nil {
			return cli.Result{}, err
		}
	}
	fileMappings, err := readMappingFile(invocation.ProjectDirectory, invocation.MappingFile)
	if err != nil {
		return cli.Result{}, migrateCLIError(err)
	}
	cliMappings, err := migrate.ParseInlineMappings(invocation.Mappings)
	if err != nil {
		return cli.Result{}, &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Message: err.Error(), TextMessage: diagnostic.AdviceText(err), Cause: err}
	}
	report, err := application.service.Migrate(ctx, cli.RecoveryProject(ctx, invocation.ProjectDirectory), Options{
		DryRun: invocation.DryRun, Finalize: invocation.Finalize, VendorUnmapped: invocation.VendorUnmapped, FileMappings: fileMappings, CLIMappings: cliMappings,
		AcceptReviewedChanges: invocation.AcceptReviewedChanges,
		InstallLatest:         invocation.Freshness == cli.FreshnessInstall,
	})
	if err != nil {
		failure := migrateCLIError(err)
		if report.SchemaVersion == 0 {
			if failure.Code == cli.CodeLocalSourceUnauthorized {
				failure.TextMessage += diagnostic.Textf("\nThen run\n%s", invocation.AuthorCommand())
			}
			if report.RolledBack {
				return cli.Result{Message: report.RecoveryMessage(), Value: map[string]bool{"rolledBack": true, "wrote": true}}, failure
			}
			return cli.Result{}, failure
		}
		_, unmapped := errors.AsType[*migrate.UnmappedPackageError](err)
		if len(report.Packages) != 0 && (unmapped || failure.Code == migrate.ReasonRootSkill || failure.Code == "finalization_blocked") {
			if summary := manualPackageSummary(report, invocation); summary != "" {
				if unmapped {
					summary += "\n" + failure.TextMessage
				} else {
					summary += diagnostic.Textf("\nThen run\n%s", invocation.AuthorCommand())
				}
				failure.TextMessage = summary
				return cli.Result{Value: report}, failure
			}
		}
		if len(report.Packages) == 0 && failure.Code == cli.CodeUnmappedPackage {
			return cli.Result{Message: report.RecoveryMessage() + migrate.FormatCoexistenceNotes(report.Notes, report.Wrote), Value: report}, failure
		}
		return cli.Result{Message: migrate.FormatCoexistenceText(report), Value: report}, failure
	}
	applied := !invocation.Finalize && !invocation.DryRun && report.Mode == "coexistence" && len(report.Mappings) != 0
	message, summarized := migrate.FormatChangeSummary(report)
	if applied {
		message = migrate.FormatMigrated(report)
	} else if !summarized {
		message = migrate.FormatCoexistenceText(report)
	}
	previewedRemoval := invocation.Finalize && invocation.DryRun
	alreadyMigrated := !invocation.Finalize && !invocation.DryRun && !report.Wrote
	switch {
	case summarized && !invocation.Finalize && invocation.DryRun:
		invocation.DryRun = false
		message += diagnostic.Textf("To migrate, run\n%s\n", invocation.AuthorCommand())
	case summarized && report.Mode == "finalized":
		check := invocation
		check.Command = cli.CommandCheck
		message += diagnostic.Textf("To check the result, run\n%s\n", check.AuthorCommand())
	case !report.FinalizationReady && !invocation.Finalize && !report.NoTesslInstallation():
		invocation.Finalize, invocation.DryRun = true, true
		lead := "To see what keeps Tessl in place, run"
		if applied {
			lead = "Tessl cannot be removed yet. To see why, run"
		}
		message += diagnostic.Textf("%s\n%s\n", lead, invocation.AuthorCommand())
	case report.FinalizationReady && (previewedRemoval || applied || alreadyMigrated):
		invocation.Finalize, invocation.DryRun = true, !invocation.Finalize
		lead := "Run"
		if applied {
			lead = "To preview removing Tessl, run"
		}
		message += diagnostic.Textf("%s\n%s\n", lead, invocation.AuthorCommand())
	}
	return cli.Result{Message: message, Value: report}, nil
}

// takeConversionCommand moves the conflicting manifest aside and reruns the
// conversion from the same project and package path, without the preview flag.
func takeConversionCommand(invocation cli.Invocation, backup string) diagnostic.CommandLine {
	directory := invocation.PublicationPath
	if directory == "" {
		directory = "."
	}
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(invocation.ProjectDirectory, directory)
	}
	move := []string{"mv"}
	from := filepath.Join(directory, manifest.Filename)
	if strings.HasPrefix(from, "-") {
		move = append(move, "--")
	}
	move = append(move, from, filepath.Join(directory, backup))
	invocation.DryRun = false
	return diagnostic.CommandLine(string(diagnostic.ShellCommand(move...)) + " && " + string(invocation.AuthorCommand()))
}

func manualPackageSummary(report migrate.MigrationReport, inv cli.Invocation) string {
	var manual []string
	artifacts := map[string]bool{}
	for _, pkg := range report.Packages {
		if pkg.Reason != migrate.ReasonRootSkill {
			continue
		}
		manual = append(manual, migrate.DiagnosticToken(pkg.TesslIdentity))
		for _, a := range pkg.Artifacts {
			if a.Kind == "skill" && a.Classification == "unsupported" {
				artifacts[pkg.TesslIdentity+"/"+a.Kind+"/"+a.ID] = true
			}
		}
	}
	for _, b := range report.Blockers {
		if b.Code != migrate.ReasonRootSkill && !((b.Code == blockerEffectiveDiff || b.Code == blockerUnsupportedArtif) && artifacts[b.ID]) {
			return ""
		}
	}
	var text strings.Builder
	text.WriteString(report.RecoveryMessage())
	if inv.Finalize {
		fmt.Fprintln(&text, "Cannot remove Tessl. Nothing was removed.")
	} else {
		action, untouched := "Migrated", " Tessl files are untouched."
		if inv.DryRun {
			action, untouched = "Would migrate", ""
		}
		fmt.Fprintf(&text, "%s %d of %d Tessl packages.%s\n", action, len(report.Mappings), len(report.Packages), untouched)
		if !report.Wrote {
			text.WriteString("No files changed.\n")
		} else if written := report.WrittenSummary(); written != "" {
			text.WriteString(written + "\n")
		}
		for _, v := range report.Vendored {
			fmt.Fprintf(&text, "Local copy: %s.\n", migrate.DiagnosticToken(v.Destination))
		}
	}
	for _, note := range migrate.WithoutOwnIgnore(report.Notes) {
		if note.Code == "unsupported" && artifacts[note.Path] {
			continue
		}
		text.WriteString(migrate.FormatCoexistenceNotes([]migrate.CoexistenceNote{note}, report.Wrote))
	}
	where := "a package-root SKILL.md"
	if len(manual) > 1 {
		where = "package-root SKILL.md files"
	}
	fmt.Fprintf(&text, "Still using Tessl: %s. ACR cannot migrate %s.\nAsk the publisher to move SKILL.md and its support files into a skill directory and reinstall through Tessl, or uninstall through Tessl and add the skill yourself.", strings.Join(manual, ", "), where)
	return text.String()
}

func readMappingFile(projectDirectory, mappingFile string) ([]migrate.Mapping, error) {
	if mappingFile == "" {
		return nil, nil
	}
	filename := mappingFile
	if !filepath.IsAbs(filename) {
		filename = filepath.Join(projectDirectory, filename)
	}
	content, err := os.ReadFile(filename)
	if err != nil {
		detail := fmt.Sprintf("%q", diagnostic.OpaqueError(err).Error())
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			detail = fmt.Sprintf("%s %s: %s", diagnostic.Escape(pathErr.Op), migrate.DiagnosticToken(pathErr.Path), diagnostic.Escape(diagnostic.OpaqueError(pathErr.Err).Error()))
		}
		return nil, mappingFileError("mapping_file_invalid", fmt.Sprintf("read migration mapping file %s: %s", migrate.DiagnosticToken(mappingFile), detail), "create or correct the mapping file and ensure it is readable, then rerun with the same --mapping-file value", err)
	}
	mappings, err := migrate.DecodeMappingFile(content)
	if err != nil {
		// An invalid source or target is classified from the typed parse error.
		// A missing file, a YAML decode, and a bad package identity are not.
		var operator *migrate.OperatorSourceError
		if errors.As(err, &operator) {
			return nil, err
		}
		var conflict *migrate.MappingConflictError

		if errors.As(err, &conflict) {
			return nil, mappingFileError(cli.CodeMappingConflict, fmt.Sprintf("mapping %s is declared more than once with different values in %s", migrate.DiagnosticToken(conflict.From), conflict.Origin), "keep one mapping for that package", err)
		}
		return nil, mappingFileError("mapping_file_invalid", diagnostic.Escape(err.Error()), "correct the mapping file to use schemaVersion: 1 with a packages list, workspace/package identities, and valid github:owner/repository sources, then rerun with the same --mapping-file value", err)
	}
	return mappings, nil
}

func mappingFileError(code, cause, fix string, err error) error {
	text := diagnostic.AdviceText(err)
	if text == "" {
		text = cause
	}
	return &Error{Code: code, Message: cause + "; " + fix, TextMessage: text + "\n" + fix, Cause: err, Actionable: true}
}

func migrateCLIError(err error) *cli.Error {
	// Only a source or target the operator typed, which the mapping parsers
	// return as OperatorSourceError, is usage. Matching the "invalid source "
	// prefix would also catch a repository URL read from an installed plugin
	// manifest, and that failure stays operational.
	var operator *migrate.OperatorSourceError
	if errors.As(err, &operator) {
		return &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Message: operator.Error(), TextMessage: operator.TextMessage(), Cause: err}
	}
	var conversionErr *tesslplugin.Error
	if errors.As(err, &conversionErr) {
		// Here the converted package is an installed one, so its field is the
		// publisher's text. Producer conversion reports through migrateError.
		// The field names a location, so it takes the token without its quotes.
		field := cli.DiagnosticToken(conversionErr.Field)
		return &cli.Error{ExitCode: cli.ExitOperational, Code: conversionErr.Code, TextMessage: conversionErr.TextMessage(), Message: diagnostic.Escape(conversionErr.Message), Field: field[1 : len(field)-1], Cause: err}
	}
	if failure, ok := errors.AsType[*cli.Error](err); ok {
		return failure
	}
	var migrationErr *Error
	if errors.As(err, &migrationErr) {
		exitCode := cli.ExitOperational
		if migrationErr.Code == "finalization_blocked" || migrationErr.Code == cli.CodeFinalizationConflict || migrationErr.Code == cli.CodeEffectiveMismatch || migrationErr.Code == cli.CodeVendorCollision {
			exitCode = cli.ExitConflict
		}
		return &cli.Error{TextMessage: migrationErr.TextMessage, ExitCode: exitCode, Code: migrationErr.Code, Message: diagnostic.Escape(migrationErr.Message), Cause: err, Remedy: diagnostic.Escape(migrationErr.Remedy), Actionable: migrationErr.Actionable}
	}
	if transaction := dependency.StateTransactionCLIError(err); transaction != nil {
		transaction.Message = diagnostic.Escape(transaction.Message)
		return transaction
	}
	var tesslTarget *realize.TesslOwnedTargetError
	if errors.As(err, &tesslTarget) {
		return &cli.Error{ExitCode: cli.ExitConflict, Code: "tessl_owned_target", Message: diagnostic.Escape(err.Error()), Cause: err}
	}
	_, schema := errors.AsType[dependency.LocalSchemaError](err)
	return &cli.Error{ExitCode: cli.ExitOperational, Code: "migrate_failed", Actionable: schema, TextMessage: diagnostic.AdviceText(err), Message: diagnostic.Escape(err.Error()), Cause: err}
}

func migrateError(err error) *cli.Error {
	var conv *tesslplugin.Error
	if errors.As(err, &conv) {
		return &cli.Error{ExitCode: cli.ExitOperational, Code: conv.Code, Actionable: conv.Code == tesslplugin.CodeManifestConflict, TextMessage: conv.TextMessage(), Message: conv.Message, Field: conv.Field, Cause: err}
	}
	var validation *manifest.ValidationErrors
	if errors.As(err, &validation) && len(validation.Issues) != 0 {
		return &cli.Error{ExitCode: cli.ExitOperational, Code: string(validation.Issues[0].Code), Field: validation.Issues[0].Field, Message: manifest.ConsumerError(validation).Error(), Cause: err}
	}
	return &cli.Error{
		ExitCode: cli.ExitOperational,
		Code:     "migrate_failed",
		Message:  fmt.Sprintf("%v", err),
		Cause:    err,
	}
}
