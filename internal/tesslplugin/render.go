package tesslplugin

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"go.yaml.in/yaml/v4"
)

const manifestTempName = ".agent-plugin.yaml.tmp"

func sortManifest(value *manifest.Manifest) {
	sort.Slice(value.Artifacts.Rules, func(left, right int) bool {
		return value.Artifacts.Rules[left].ID < value.Artifacts.Rules[right].ID
	})
	sort.Slice(value.Artifacts.Skills, func(left, right int) bool {
		return value.Artifacts.Skills[left].ID < value.Artifacts.Skills[right].ID
	})
	sort.Slice(value.Artifacts.Scripts, func(left, right int) bool {
		return value.Artifacts.Scripts[left].ID < value.Artifacts.Scripts[right].ID
	})
	sort.Slice(value.Artifacts.Hooks, func(left, right int) bool {
		return value.Artifacts.Hooks[left].ID < value.Artifacts.Hooks[right].ID
	})
}

func renderManifest(value manifest.Manifest) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(value); err != nil {
		return nil, fmt.Errorf("encode %s: %w", manifest.Filename, err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("close YAML encoder: %w", err)
	}
	return bytes.TrimPrefix(buffer.Bytes(), []byte("---\n")), nil
}

func writeManifest(root *os.Root, rendered []byte, dryRun bool) (wrote bool, err error) {
	existing, present, err := readExistingManifest(root)
	if err != nil {
		return false, err
	}
	if present {
		if bytes.Equal(existing, rendered) {
			return false, nil
		}
		conflict := conversionError(CodeManifestConflict, manifest.Filename,
			"Your %s differs from the Tessl conversion. Nothing changed. Keep your manifest, or back it up before adopting the proposed changes.", manifest.Filename)
		if !dryRun {
			conflict.text += "\nUse --dry-run to compare the manifests."
			return false, conflict
		}
		before := strings.Split(string(existing), "\n")
		after := strings.Split(string(rendered), "\n")
		for len(before) > 0 && len(after) > 0 && before[0] == after[0] {
			before, after = before[1:], after[1:]
		}
		for len(before) > 0 && len(after) > 0 && before[len(before)-1] == after[len(after)-1] {
			before, after = before[:len(before)-1], after[:len(after)-1]
		}
		var diff strings.Builder
		for _, side := range []struct {
			prefix string
			lines  []string
		}{{"- ", before}, {"+ ", after}} {
			for _, line := range side.lines {
				fmt.Fprintf(&diff, "\n%s%s", side.prefix, diagnostic.Escape(line))
			}
		}
		conflict.text += diff.String()
		conflict.Message += diff.String()
		return false, conflict
	}
	if dryRun {
		return false, nil
	}
	if err := removeIfPresent(root, manifestTempName); err != nil {
		return false, err
	}
	file, err := root.OpenFile(manifestTempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return false, fmt.Errorf("create %s: %w", manifestTempName, err)
	}
	committed := false
	closed := false
	defer func() {
		if !closed {
			if closeErr := file.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close %s: %w", manifestTempName, closeErr))
			}
		}
		if !committed {
			if removeErr := removeIfPresent(root, manifestTempName); removeErr != nil {
				err = errors.Join(err, removeErr)
			}
		}
	}()
	if _, copyErr := io.Copy(file, bytes.NewReader(rendered)); copyErr != nil {
		return false, fmt.Errorf("write %s: %w", manifestTempName, copyErr)
	}
	if syncErr := file.Sync(); syncErr != nil {
		return false, fmt.Errorf("sync %s: %w", manifestTempName, syncErr)
	}
	if closeErr := file.Close(); closeErr != nil {
		closed = true
		return false, fmt.Errorf("close %s: %w", manifestTempName, closeErr)
	}
	closed = true
	if renameErr := root.Rename(manifestTempName, manifest.Filename); renameErr != nil {
		return false, fmt.Errorf("publish %s: %w", manifest.Filename, renameErr)
	}
	committed = true
	return true, nil
}

func removeIfPresent(root *os.Root, name string) error {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", name, err)
	}
	return nil
}

func readExistingManifest(root *os.Root) ([]byte, bool, error) {
	data, err := root.ReadFile(manifest.Filename)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read existing %s: %w", manifest.Filename, err)
	}
	return data, true, nil
}
