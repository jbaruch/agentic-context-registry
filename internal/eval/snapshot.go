package eval

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

var errDirty = errors.New("Commit changes to the eval package and suite before running.")
var commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	exe, err := agentexec.AbsoluteExecutable("git")
	if err != nil {
		return nil, err
	}
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	env = append(env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	limit := int64(1 << 20)
	if args[0] == "cat-file" {
		limit = 256 << 20
	}
	return agentexec.Capture(ctx, dir, exe, env, limit, append([]string{"-c", "core.fsmonitor=false"}, args...)...)
}

func head(ctx context.Context, dir string) (string, error) {
	out, err := gitOutput(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	id := strings.TrimSpace(string(out))
	if err != nil || !commitID.MatchString(id) {
		return "", errors.New("commit the eval package and suite in a Git checkout before running")
	}
	return id, nil
}

func evalWorkspace(dir string) (string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	parent, err := agentexec.CheckAncestors(os.TempDir(), true, info)
	if err != nil {
		return "", errors.New("set TMPDIR to a directory outside the project and Git checkouts")
	}
	return os.MkdirTemp(parent, "acr-eval-*")
}

func previewSuite(ctx context.Context, input cli.Invocation, dir string) (pkg manifest.Manifest, scenarios []scenario, err error) {
	// An unpacked distribution still supports the shipped offline preview.
	_, err = agentexec.CheckAncestors(dir, true)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return loadSuite(input, dir)
	}
	if !errors.Is(err, agentexec.ErrInCheckout) {
		return pkg, nil, err
	}
	dest, err := evalWorkspace(dir)
	if err != nil {
		return pkg, nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dest)) }()
	rev, err := snapshot(ctx, dir, dest)
	if err != nil {
		return pkg, nil, err
	}
	return selectSuite(input, dest, rev.pkg)
}

type revision struct {
	commit string
	pkg    manifest.Manifest
}

func snapshot(ctx context.Context, source, dest string) (revision, error) {
	for _, key := range strings.Fields("GIT_DIR GIT_COMMON_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_CEILING_DIRECTORIES GIT_DISCOVERY_ACROSS_FILESYSTEM GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT GIT_CONFIG GIT_IMPLICIT_WORK_TREE GIT_GRAFT_FILE GIT_SHALLOW_FILE GIT_REPLACE_REF_BASE GIT_NAMESPACE") {
		if _, ok := os.LookupEnv(key); ok {
			return revision{}, errors.New("Unset Git repository redirects before evaluating a checkout.")
		}
	}
	id, err := head(ctx, source)
	if err != nil {
		return revision{}, err
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return revision{}, err
	}
	defer root.Close()
	const maxEntries = 10000
	const maxBytes = 256 << 20
	objects := publish.GitObjects(gitOutput)
	contents, err := objects.Blob(ctx, source, id+":./"+manifest.Filename)
	if err != nil {
		return revision{}, errDirty
	}
	pkg, files, err := manifest.SelectBoundedContent(root, contents, maxEntries)
	if err != nil {
		return revision{}, errDirty
	}
	suite, err := pkg.EvalsPath()
	if err != nil {
		return revision{}, err
	}
	live, err := openSuite(root, suite)
	if err != nil {
		return revision{}, failure("invalid_evals", "Check the live suite: %v", err)
	}
	defer live.Close()
	if info, err := live.Lstat("results.json"); err == nil && !info.Mode().IsRegular() {
		return revision{}, failure("invalid_evals", "results.json must be a regular file without symlinks")
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return revision{}, err
	}
	skip := func(name string) bool {
		return name == path.Join(suite, "results.json") || name == path.Join(suite, "README.md") ||
			!strings.HasPrefix(name, suite+"/") && pkg.Excluded(name)
	}
	err = fs.WalkDir(manifest.EntryLimitedFS(live.FS(), maxEntries), ".", func(name string, d fs.DirEntry, err error) error {
		name = path.Join(suite, name)
		if err == nil && !d.IsDir() && !skip(name) {
			files = append(files, name)
		}
		return err
	})
	if err != nil {
		return revision{}, errDirty
	}
	paths := append(pkg.DeclaredFiles(), suite)
	for _, skill := range pkg.Artifacts.Skills {
		paths = append(paths, skill.Path)
	}
	staged, err := gitOutput(ctx, source, append([]string{"--literal-pathspecs", "diff", "--cached", "--relative", "--name-only", "--no-renames", "-z", id, "--"}, paths...)...)
	if err != nil {
		return revision{}, err
	}
	for name := range strings.SplitSeq(string(staged), "\x00") {
		if name != "" && !skip(name) {
			return revision{}, errDirty
		}
	}
	entries, err := objects.Tree(ctx, source, id, true, paths...)
	if err != nil {
		return revision{}, err
	}
	remaining := int64(maxBytes)
	wanted := map[string]bool{}
	for _, file := range files {
		wanted[file] = true
	}
	occupied := manifest.DistributionPaths{}
	for _, entry := range entries {
		name := entry.Path
		if skip(name) {
			continue
		}
		if !wanted[name] || len(entries) > maxEntries || (entry.Mode != "100644" && entry.Mode != "100755") {
			return revision{}, errDirty
		}
		if err := occupied.Add(name, false); err != nil {
			return revision{}, err
		}
		delete(wanted, name)
		data := contents
		if name != manifest.Filename {
			data, err = objects.Blob(ctx, source, entry.OID)
			if err != nil {
				return revision{}, err
			}
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return revision{}, errors.New("eval inputs exceed 256 MiB")
		}
		local, mode, err := readRegular(root, name, int64(len(data)))
		if err != nil || !bytes.Equal(local, data) || (mode&0111 != 0) != (entry.Mode == "100755") {
			return revision{}, errDirty
		}
		file := publish.File{Path: name, Mode: mode, Content: data}
		if err := file.Materialize(dest); err != nil {
			return revision{}, err
		}
	}
	if len(wanted) > 0 {
		return revision{}, errDirty
	}
	return revision{id, pkg}, nil
}
