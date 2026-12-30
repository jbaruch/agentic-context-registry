//go:build darwin || linux

package eval

import (
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
)

func skillPaths(rev revision, root string) (map[string]string, error) {
	paths := map[string]string{}
	for _, skill := range rev.pkg.Artifacts.Skills {
		if rev.skill != "" && rev.skill != skill.ID {
			continue
		}
		name, err := adapter.NativeArtifactName("github:"+rev.pkg.Name, skill.ID)
		if err != nil {
			return nil, err
		}
		paths[filepath.Join(root, name, "SKILL.md")] = skill.ID
	}
	return paths, nil
}

func (out *invocationResult) recordRead(in invocation, paths map[string]string, path string) {
	id := paths[strings.TrimPrefix(filepath.Clean(path), in.dir+string(filepath.Separator))]
	if in.treatment && id != "" && !slices.Contains(out.activated, id) {
		out.activated = append(out.activated, id)
	}
}

func readNativeStream(r io.Reader, event func([]byte) (bool, error)) error {
	invalid := errors.New("invalid native event stream; check CLI compatibility")
	lines := agentexec.NewStream(r, invalid)
	var done bool
	for lines.Scan() {
		if done {
			return invalid
		}
		var err error
		done, err = event(lines.Bytes())
		if err != nil {
			return err
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	if !done {
		return io.ErrUnexpectedEOF
	}
	return nil
}
