package dependency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
)

type localAuthorization struct {
	SchemaVersion int    `json:"schemaVersion"`
	Project       string `json:"project"`
	Source        string `json:"source"`
	Path          string `json:"path"`
	SourceRoot    string `json:"sourceRoot"`
	Pending       bool   `json:"pending,omitempty"`
}

func localDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// localAuthorizationPath resolves through the nearest existing ancestor before
// enforcing the outside-project boundary, including a not-yet-created store.
func localAuthorizationPath(project, source string) (filename, identity string, err error) {
	store, err := freshness.DefaultStore()
	if err != nil {
		return "", "", err
	}
	key, identity, err := freshness.ProjectIdentity(project)
	if err != nil {
		return "", "", err
	}
	base, err := canonicalFuturePath(store.BaseDirectory)
	if err != nil {
		return "", "", err
	}
	projectRoot, err := localRoot(project, ".")
	if err != nil {
		return "", "", err
	}
	if withinDirectory(projectRoot, base) {
		return "", "", errors.New("ACR_STATE_HOME must be outside the project")
	}
	for _, directory := range []string{filepath.Join(base, "local"), filepath.Join(base, "local", key)} {
		info, inspectErr := os.Lstat(directory)
		if errors.Is(inspectErr, os.ErrNotExist) {
			break
		}
		if inspectErr != nil {
			return "", "", inspectErr
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
			return "", "", fmt.Errorf("authorization directory %s must be a real directory with permissions 0700", directory)
		}
	}
	return filepath.Join(base, "local", key, strings.TrimPrefix(localDigest(source), "sha256:")+".json"), identity, nil
}

func canonicalFuturePath(value string) (string, error) {
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err == nil {
		return canonical, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(absolute)
	if parent == absolute {
		return "", err
	}
	parent, err = canonicalFuturePath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(absolute)), nil
}

func withinDirectory(root, value string) bool {
	relative, err := filepath.Rel(root, value)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func readAuthorization(filename string) (data []byte, err error) {
	directory, err := openAuthorizationDirectory(filename, false)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	return directory.read(filepath.Base(filename))
}

func localStoreError(declaration Declaration, cause error) error {
	err := fmt.Errorf("%s at %q: %w", declaration.Source, declaration.Path, cause)
	return &LocalSourceError{Code: cli.CodeLocalSourceUnauthorized, storeUnavailable: true, Err: diagnostic.WithAdvice(err, "Correct the authorization store location or permissions, then retry")}
}

func authorizeLocal(project string, declaration Declaration) (string, error) {
	filename, identity, err := localAuthorizationPath(project, declaration.Source)
	if err != nil {
		return "", localStoreError(declaration, err)
	}
	data, err := readAuthorization(filename)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", localStoreError(declaration, err)
		}
		return "", localError(project, cli.CodeLocalSourceUnauthorized, declaration, errors.New("this machine has not authorized the directory"))
	}
	var record localAuthorization
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return "", localError(project, cli.CodeLocalSourceUnauthorized, declaration, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", localError(project, cli.CodeLocalSourceUnauthorized, declaration, errors.New("authorization contains trailing data"))
	}
	if record.SchemaVersion != 1 || record.Pending || record.Project != identity || record.Source != declaration.Source || record.Path != declaration.Path {
		return "", localError(project, cli.CodeLocalSourceUnauthorized, declaration, errors.New("no matching completed authorization on this machine"))
	}
	root, err := localRoot(project, declaration.Path)
	if err != nil {
		return "", localError(project, cli.CodeLocalSourceUnavailable, declaration, err)
	}
	if withinDirectory(root, filename) {
		return "", localStoreError(declaration, errors.New("ACR_STATE_HOME must be outside the local source tree"))
	}
	if record.SourceRoot != localDigest("acr-local-source-v1\x00"+root) {
		return "", localError(project, cli.CodeLocalSourceUnauthorized, declaration, errors.New("authorization named a different canonical directory"))
	}
	return root, nil
}

// LocalNotice reports authorization without adopting content or accessing a
// network. The text form puts the advice on its own line.
func LocalNotice(ctx context.Context, project string, declaration Declaration) (message, text string) {
	if preview, ok := ctx.Value(localPreviewKey{}).(*localPreview); ok && preview.source == declaration.Source && preview.path == declaration.Path {
		return localAdvice(fmt.Sprintf("Would authorize local directory %s on this machine.", preview.path))
	}
	_, err := authorizeLocal(project, declaration)
	return localNotice(declaration, true, err)
}

func localNotice(declaration Declaration, locked bool, err error) (message, text string) {
	if local, ok := errors.AsType[*LocalSourceError](err); ok && local.Code == cli.CodeLocalSourceUnauthorized && !local.storeUnavailable {
		message := fmt.Sprintf("This machine has not authorized local directory %q.", declaration.Path)
		return message, diagnostic.Escape(message)
	}
	status := "authorized on this machine"
	if err != nil {
		status = "not authorized on this machine; " + diagnostic.Escape(err.Error())
	}
	verb := "declared"
	if locked {
		verb = "installed"
	}
	return localAdvice(fmt.Sprintf("%s is %s from local path %q (%s).", declaration.Source, verb, declaration.Path, status))
}

func localAdvice(message string) (string, string) {
	message += " Local dependency state is user/machine-specific"
	const advice = "do not commit this local row."
	return message + "; " + advice, diagnostic.Escape(message) + "\n" + advice
}

// ChangeLocalRemoval revokes authorization transactionally around a local
// uninstall. Missing authorization needs no store creation or source access.
func ChangeLocalRemoval(project, source string, operation func() error) error {
	return changeLocalAuthorization(project, source, nil, operation)
}

func changeLocalAuthorization(project, source string, next *localAuthorization, operation func() error) error {
	return changeLocalAuthorizationWith(project, source, next, operation, writeAuthorization)
}

// UnavailableLocalPaths lists the local declarations that need a grant on this machine.
func (project Project) UnavailableLocalPaths(directory string) []string {
	var missing []string
	for _, declaration := range project.Dependencies {
		if declaration.Requested == RequestedLocal {
			if _, err := authorizeLocal(directory, declaration); err != nil {
				local, ok := errors.AsType[*LocalSourceError](err)
				if !ok || local.Code != cli.CodeLocalSourceUnauthorized || local.storeUnavailable {
					continue
				}
				missing = append(missing, declaration.Path)
			}
		}
	}
	return missing
}

// SchemaUpgradeCommands lists the explicit grants needed to install a copied
// project. A checkout with all its grants can use the ordinary install.
func (project Project) SchemaUpgradeCommands(directory string) []string {
	paths := project.UnavailableLocalPaths(directory)
	slices.Sort(paths)
	var commands []string
	for _, path := range paths {
		commands = append(commands, cli.ProjectCommand(directory, "acr", "install", localInstallArgument(path), "--lock-only"))
	}
	return append(commands, cli.ProjectCommand(directory, "acr", "install"))
}
