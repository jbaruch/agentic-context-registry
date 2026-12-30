//go:build darwin || linux

package eval

import (
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

var errOrdinaryTurn = errors.New("native turn did not finish")

// Omit the remainder of a credential-bearing header or assignment, including
// quoted values and authorization schemes. Keep unrelated diagnostic lines.
var credentials = regexp.MustCompile(`(?i)[\w.-]*(?:api[_-]?key|token|secret|password|authorization|cookie)["']?\s*[:=][^\r\n]*|(?:bearer|basic)\s+[^\s,;"]+|AIza[\w-]{30,}|(?:sk-|key_|ghp_|github_pat_|ya29\.)[\w.-]+`)

// Keep a bounded diagnostic. Discard overflow instead of printing a partial credential.
type nativeDiagnostic struct {
	key      string
	text     []byte
	overflow bool
}

func (d *nativeDiagnostic) Write(p []byte) (int, error) {
	if len(p) > 8192-len(d.text) {
		d.overflow = true
	} else if !d.overflow {
		d.text = append(d.text, p...)
	}
	return len(p), nil
}

func (d *nativeDiagnostic) err() error {
	if d.overflow {
		return errors.New("CLI diagnostic exceeded the output limit")
	}
	return cliDiagnostic(string(d.text), d.key)
}

func cliDiagnostic(message, key string) error {
	if len(message) > 8192 {
		return errors.New("CLI diagnostic exceeded the output limit")
	}
	text := strings.TrimSpace(message)
	if text == "" {
		return nil
	}
	if key != "" {
		text = strings.ReplaceAll(text, key, "[redacted]")
	}
	return errors.New(diagnostic.Escape(credentials.ReplaceAllString(text, "[redacted]")))
}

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
