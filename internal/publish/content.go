package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"os"
	"path/filepath"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packagemode"
)

// FileMetadata records distribution bytes, including implicit root licenses.
// The v1 content hash covers only the manifest and declared artifacts.
type FileMetadata struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func describeContent(value manifest.Manifest, files []File) (contentHash string, descriptions []FileMetadata, err error) {
	if err := checkDistribution(files); err != nil {
		return "", nil, err
	}
	root, err := os.MkdirTemp("", "acr-publish-content-*")
	if err != nil {
		return "", nil, fmt.Errorf("create package content verification directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(root); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove package content verification directory: %w", removeErr))
		}
	}()

	ordered := append([]File(nil), files...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left].Path < ordered[right].Path })
	descriptions = make([]FileMetadata, 0, len(ordered))
	for _, file := range ordered {
		if err := file.Materialize(root); err != nil {
			return "", nil, err
		}
		digest := sha256.Sum256(file.Content)
		descriptions = append(descriptions, FileMetadata{
			Path: file.Path, Mode: fmt.Sprintf("%04o", packagemode.Normalize(file.Mode)), Size: int64(len(file.Content)), SHA256: hex.EncodeToString(digest[:]),
		})
	}
	contentHash, err = dependency.HashPackageFiles(root, value)
	if err != nil {
		return "", nil, fmt.Errorf("hash Git package content: %w", err)
	}
	return contentHash, descriptions, nil
}

// Materialize writes a validated package file into a private, fresh destination.
func (file File) Materialize(root string) error {
	target := filepath.Join(root, filepath.FromSlash(file.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create package directory for %q: %w", file.Path, err)
	}
	mode := packagemode.Normalize(file.Mode)
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return diagnostic.WithAdvice(fmt.Errorf("materialize package file %q: %w", file.Path, err), "rename the conflicting source path and update its declarations before retrying")
	}
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("create package file %q: %w", file.Path, err), "verify temporary storage is writable and retry")
	}
	_, writeErr := output.Write(file.Content)
	modeErr := output.Chmod(mode)
	if err := errors.Join(writeErr, modeErr, output.Close()); err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("materialize package file %q: %w", file.Path, err), "verify temporary storage is writable and retry")
	}
	return nil
}
