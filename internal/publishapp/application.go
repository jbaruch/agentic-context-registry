// Package publishapp wires immutable package publishing to the CLI boundary.
package publishapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshnessapp"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

// Application adds publishing to the shipped application stack.
type Application struct {
	service  *Service
	fallback cli.Application
}

// NewApplication constructs publishing with freshness, realization, and
// dependency fallbacks. Freshness options are forwarded untouched; publishing
// interprets none of them itself.
func NewApplication(client dependency.Remote, version string, freshnessOptions ...freshnessapp.Option) *Application {
	return &Application{
		service:  NewService(publish.NewBuilder(version), client),
		fallback: freshnessapp.NewApplication(client, freshnessOptions...),
	}
}

func newApplication(service *Service, fallback cli.Application) *Application {
	return &Application{service: service, fallback: fallback}
}

// Execute dispatches authored validation and publish, delegating other commands.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	if invocation.Command == cli.CommandValidate {
		target := invocation.ValidationPath
		if target == "" {
			target = "."
		}
		// Concatenate rather than Join so symlink/.. spellings survive; skip "." parts.
		if project := invocation.ProjectDirectory; !filepath.IsAbs(target) && project != "" && project != "." {
			if target == "." {
				target = project
			} else {
				target = project + string(filepath.Separator) + target
			}
		}
		result, err := validateAt(ctx, target, invocation)
		// Text refusals carry only the diagnostic. The ordered issue list belongs to the JSON envelope.
		if err != nil && invocation.Output != cli.OutputJSON {
			return cli.Result{}, err
		}
		return result, err
	}
	if invocation.Command != cli.CommandPublish {
		return application.fallback.Execute(ctx, invocation)
	}
	target := invocation.PublicationPath
	if target == "" {
		target = "."
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(invocation.ProjectDirectory, target)
	}
	result, err := application.service.publish(ctx, target, invocation)
	if err != nil {
		if publish.OutsideRepository(err) {
			validate := invocation
			validate.Command = cli.CommandValidate
			validate.ValidationPath = invocation.PublicationPath
			invocation.DryRun = true
			return cli.Result{}, cli.Error{ExitCode: cli.ExitOperational, Code: publish.CodeGitAccess, Cause: err, Actionable: true}.WithMessage("Publishing requires a tagged Git checkout. Nothing was uploaded.\nTo check this directory, run %s\nOnce this path contains a clean checkout at the package version tag, preview publication with %s", validate.AuthorCommand(), invocation.AuthorCommand())
		}
		return cli.Result{}, publicationError(err)
	}
	message := fmt.Sprintf("Published immutable release %s with %d assets.", result.Tag, len(result.Assets))
	if !invocation.DryRun && result.ReleaseURL != "" {
		message += "\n" + diagnostic.Escape(result.ReleaseURL)
	}
	if invocation.DryRun {
		message = fmt.Sprintf("Release %s is publishable with %d assets. Nothing was uploaded.\nRerun without --dry-run to upload it.", result.Tag, len(result.Assets))
	}
	return cli.Result{Message: message, Value: result}, nil
}

func publicationError(err error) error {
	var refusal *publish.Error
	if errors.As(err, &refusal) {
		actionable := refusal.Actionable || refusal.Code == publish.CodeReleaseExists || dependency.IsGitHubStatus(refusal, http.StatusUnprocessableEntity)
		return &cli.Error{ExitCode: cli.ExitOperational, Actionable: actionable, Code: refusal.Code, Message: refusal.Message, TextMessage: refusal.TextMessage, Cause: err}
	}
	var validation *manifest.ValidationErrors
	if errors.As(err, &validation) && len(validation.Issues) != 0 {
		code := string(validation.Issues[0].Code)
		return &cli.Error{ExitCode: cli.ExitOperational, Code: code, Field: validation.Issues[0].Field, Message: validation.Error(), Cause: err}
	}
	return &cli.Error{ExitCode: cli.ExitOperational, Code: "publish_failed", Message: err.Error(), Cause: err}
}
