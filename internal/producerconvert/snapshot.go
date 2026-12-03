package producerconvert

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/tarball"
)

type fileState struct {
	Link      string `json:"link,omitempty"`
	Digest    string `json:"digest,omitempty"`
	Mode      uint32 `json:"mode"`
	Directory bool   `json:"directory,omitempty"`
	Content   []byte `json:"-"`
}

type tree map[string]fileState

// Use the opened snapshot's metadata when every later conversion consumer asks
// whether a file's original bytes must be preserved as a notice.
func (t tree) distributionNotice(name, selected string) (bool, error) {
	if t[name].Directory {
		return false, nil
	}
	return distributionNotice(name, selected, func(name string) (fs.FileMode, error) {
		state, exists := t[name]
		if !exists {
			return 0, fs.ErrNotExist
		}
		mode := fs.FileMode(state.Mode)
		if state.Link != "" {
			mode |= fs.ModeSymlink
		}
		return mode, nil
	})
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// repositoryBoundary locates the enclosing checkout without invoking Git or
// following a symlink in the selected path. Standalone packages use themselves.
func repositoryBoundary(selected string) (string, string, error) {
	if selected == "" {
		selected = "."
	}
	for _, part := range strings.Split(filepath.ToSlash(selected), "/") {
		if part == ".." {
			return "", "", refuse("unsafe_path", selected, "parent traversal is unsupported; pass a direct package path")
		}
	}
	absolute, err := filepath.Abs(selected)
	if err != nil {
		return "", "", err
	}
	if err := validateSelectedPath(absolute); err != nil {
		return "", "", err
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		return "", "", refuse("unsafe_path", selected, "selected package must be a directory; symlinks and regular files are unsupported")
	}
	boundary := absolute
	found := false
	for current := absolute; ; current = filepath.Dir(current) {
		if info, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
			if info.Mode()&fs.ModeSymlink != 0 {
				return "", "", refuse("unsafe_path", current, ".git cannot be a symlink")
			}
			boundary, found = current, true
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", "", err
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	if !found {
		boundary = absolute
	}
	relative, err := filepath.Rel(boundary, absolute)
	if err != nil {
		return "", "", err
	}
	root, err := os.OpenRoot(boundary)
	if err != nil {
		return "", "", err
	}
	err = checkParents(root, path.Join(filepath.ToSlash(relative), "placeholder"))
	err = errors.Join(err, root.Close())
	return boundary, filepath.ToSlash(relative), err
}

// Inspect every selected component before choosing a standalone boundary. The
// three macOS filesystem anchors have fixed system spellings; custom aliases,
// including aliases below those anchors, never confer selection authority.
func validateSelectedPath(absolute string) error {
	volume := filepath.VolumeName(absolute)
	current := volume + string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(absolute, current), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if runtime.GOOS == "darwin" && (current == "/var" || current == "/tmp" || current == "/etc") {
				target, err := os.Readlink(current)
				if err != nil {
					return err
				}
				if target == "private"+current || target == "/private"+current {
					anchor, err := os.Lstat("/private")
					if err != nil {
						return err
					}
					real, err := os.Lstat("/private" + current)
					if err != nil {
						return err
					}
					if anchor.IsDir() && real.IsDir() {
						continue
					}
				}
			}
			return refuse("unsafe_path", current, "selected path contains a custom directory symlink; select its regular directory directly")
		}
		if !info.IsDir() {
			return refuse("unsafe_path", current, "selected path must contain only regular directories")
		}
	}
	return nil
}

func checkParents(root *os.Root, filename string) error {
	if err := tarball.ValidateName(filename); err != nil {
		return refuse("unsafe_path", filename, "use a confined relative path")
	}
	directory := path.Dir(filename)
	if directory == "." {
		return nil
	}
	parts := strings.Split(directory, "/")
	for i := range parts {
		current := strings.Join(parts[:i+1], "/")
		info, err := root.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect parent %s: %w", current, err)
		}
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			return refuse("unsafe_path", current, "symlink or non-directory parent; restore a regular directory")
		}
	}
	return nil
}

func readState(root *os.Root, filename string) (fileState, error) {
	data, info, err := readRegular(root, filename)
	if err != nil {
		return fileState{}, err
	}
	return fileState{Digest: digest(data), Mode: uint32(info.Mode().Perm()), Content: data}, nil
}

func readRegular(root *os.Root, filename string) ([]byte, fs.FileInfo, error) {
	if err := checkParents(root, filename); err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(filename)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, refuse("unsafe_path", filename, "only regular files can be converted; replace the symlink or special file")
	}
	f, err := root.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	opened, err := f.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, f.Close())
	}
	if !os.SameFile(info, opened) {
		return nil, nil, errors.Join(refuse("source_changed", filename, "file changed while opening; rerun the dry-run"), f.Close())
	}
	data, readErr := io.ReadAll(f)
	if err := errors.Join(readErr, f.Close()); err != nil {
		return nil, nil, err
	}
	again, err := root.Lstat(filename)
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(info, again) || info.Mode() != again.Mode() {
		return nil, nil, refuse("source_changed", filename, "file changed while reading; rerun the dry-run")
	}
	return data, again, nil
}

// Consumer surfaces are outside producer ownership. They are neither followed
// nor edited; Git internals likewise are not source files or receipt inputs.
func excluded(filename string) bool {
	first, _, _ := strings.Cut(strings.ToLower(filename), "/")
	switch first {
	case ".git", ".tessl", ".agents", ".claude", ".codex", ".cursor", ".grok", ".gemini", ".vscode", ".openhands":
		return true
	}
	return strings.EqualFold(filename, ReceiptPath) || first == transactionPath || strings.EqualFold(filename, ".github/mcp.json")
}

func sensitiveFile(filename string) bool {
	base := strings.ToLower(path.Base(filename))
	return base == ".env" || strings.HasPrefix(base, ".env.") && base != ".env.example"
}

// snapshotExclusion returns the outermost path a fresh walk would skip.
func snapshotExclusion(name string) (top string) {
	for ancestor := name; ancestor != "."; ancestor = path.Dir(ancestor) {
		if excluded(ancestor) || sensitiveFile(ancestor) {
			top = ancestor
		}
	}
	return top
}

func (state fileState) regularFingerprint() bool {
	encoded, ok := strings.CutPrefix(state.Digest, "sha256:")
	if !ok || len(encoded) != sha256.Size*2 || state.Directory || state.Link != "" || state.Mode != 0o644 && state.Mode != 0o755 {
		return false
	}
	_, err := hex.DecodeString(encoded)
	return err == nil
}

// legacySnapshotExcluded preserves the old walk's exact-case exclusions.
func legacySnapshotExcluded(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	switch first {
	case ".git", ".tessl", ".agents", ".claude", ".codex", ".cursor", ".gemini", ".vscode", ".openhands", transactionPath:
		return true
	}
	return name == ReceiptPath || within(ReceiptPath, name) || name == ".github/mcp.json" || within(".github/mcp.json", name)
}

// legacySnapshotPaths admits only recorded files that the old walk could see
// and the fresh walk would skip. A false entry permits walking to a recorded
// file, without admitting its siblings or adding directory fingerprints.
func legacySnapshotPaths(output tree) map[string]bool {
	var paths map[string]bool
	for name, state := range output {
		if state.Directory || !fs.ValidPath(name) || legacySnapshotExcluded(name) {
			continue
		}
		top := snapshotExclusion(name)
		if top == "" {
			continue
		}
		if paths == nil {
			paths = make(map[string]bool)
		}
		for ancestor := name; ; ancestor = path.Dir(ancestor) {
			paths[ancestor] = paths[ancestor] || ancestor == name
			if ancestor == top {
				break
			}
		}
	}
	return paths
}

func snapshot(root *os.Root, selected string, legacyPaths map[string]bool) (tree, error) {
	result := tree{}
	err := fs.WalkDir(root.FS(), ".", func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// Unrelated directories are only searched for producer markers.
			// An inaccessible directory is outside the selected input tree.
			if errors.Is(walkErr, fs.ErrPermission) && !relevantPath(selected, filename) && !within(filename, selected) {
				return fs.SkipDir
			}
			return walkErr
		}
		if filename == "." {
			return nil
		}
		// Match exact directory entries rather than opening receipt-provided paths.
		parentFile, legacyParent := legacyPaths[path.Dir(filename)]
		protected := excluded(filename) || sensitiveFile(filename) || legacyParent && !parentFile
		if protected {
			file, listed := legacyPaths[filename]
			if entry.IsDir() {
				if listed && !file {
					return nil
				}
				return fs.SkipDir
			}
			if !file {
				return nil
			}
		}
		relevant := relevantPath(selected, filename)
		marker := filename == ".tessl-plugin/plugin.json" || path.Base(filename) == "agent-plugin.yaml" || path.Base(filename) == "tile.json" || strings.HasSuffix(filename, "/.tessl-plugin/plugin.json")
		notice := false
		if !entry.IsDir() {
			var noticeErr error
			notice, noticeErr = distributionNotice(filename, selected, func(name string) (fs.FileMode, error) {
				info, err := root.Lstat(name)
				if err != nil {
					return 0, err
				}
				return info.Mode(), nil
			})
			if noticeErr != nil {
				return noticeErr
			}
		}
		notice = notice && (path.Dir(filename) == "." || within(path.Dir(filename), selected))
		if !relevant && !entry.IsDir() {
			// Discovery uses directory entries only: never open unrelated
			// documents, secrets, symlinks or special files for fingerprinting.
			if marker || notice {
				result[filename] = fileState{Mode: 0o644}
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			target, err := root.Readlink(filename)
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			result[filename] = fileState{Link: target, Digest: digest([]byte(target)), Mode: uint32(info.Mode().Perm())}
			return nil
		}
		if entry.IsDir() {
			if !relevant {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			result[filename] = fileState{Directory: true, Mode: uint32(info.Mode().Perm())}
			return nil
		}
		state, err := readState(root, filename)
		if err != nil {
			return err
		}
		if protected {
			state.Content = nil
		}
		result[filename] = state
		return nil
	})
	return result, err
}

func fingerprints(value tree) tree {
	result := tree{}
	for name, state := range value {
		state.Content = nil
		result[name] = state
	}
	return result
}
func matches(a, b tree) bool { return reflect.DeepEqual(fingerprints(a), fingerprints(b)) }

// The selected authored tree and delivery files are conversion inputs. Consumer
// configuration is preserved without reading it. Other repository entries are
// inspected only for competing producer markers and ancestor license notices.
func relevantPath(selected, filename string) bool {
	return ((selected == filename || within(selected, filename)) && !consumerFile(filename)) || strings.HasPrefix(filename, ".github/") || filename == ".github" || filename == "agent-plugin.yaml"
}

// Live transactions compare exact modes and directories. Portable receipts bind
// file bytes and executable status, matching Git's checkout contract; empty
// directories and owner/group read permissions are not versioned output.
func receiptFingerprints(value tree) tree {
	result := tree{}
	for name, state := range value {
		if state.Directory {
			continue
		}
		state.Content = nil
		if state.Mode&0o111 != 0 {
			state.Mode = 0o755
		} else {
			state.Mode = 0o644
		}
		result[name] = state
	}
	return result
}
