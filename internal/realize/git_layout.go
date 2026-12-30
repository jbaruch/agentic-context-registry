package realize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// A layout binds the selected project, Git's discovery answers and the
// filesystem objects that made those answers usable. It is never persisted.
type gitLayout struct {
	prefix, worktreeID     string
	linked, commonOverride bool
	project, marker        gitAnchor
	private, common, info  gitFenceDirectory
	anchors                []gitAnchor
}

type gitAnchor struct {
	path      string
	component gitComponent
	info      os.FileInfo
}

func (anchor gitAnchor) read() (os.FileInfo, error) {
	if anchor.component == gitMarker || anchor.component == gitCommonMarker || anchor.info == nil {
		return namedTransactionLstat(anchor.path)
	}
	return namedTransactionStat(anchor.path)
}

func (anchor gitAnchor) matches(info os.FileInfo) bool {
	if anchor.info == nil || info == nil {
		return anchor.info == nil && info == nil
	}
	if !sameTransactionFile(anchor.info, info) || anchor.info.Mode().Type() != info.Mode().Type() {
		return false
	}
	return !anchor.info.Mode().IsRegular() || anchor.info.Mode() == info.Mode() &&
		anchor.info.Size() == info.Size() && anchor.info.ModTime().Equal(info.ModTime()) &&
		fileGenerationOf(anchor.info) == fileGenerationOf(info)
}

func (anchor gitAnchor) verify() error {
	info, err := anchor.read()
	if err != nil && (!errors.Is(err, os.ErrNotExist) || anchor.info != nil) {
		return gitMetadata(gitVerifyOperation, anchor.component, "", err)
	}
	if !anchor.matches(info) {
		return gitMetadata(gitVerifyOperation, anchor.component, gitChanged, nil)
	}
	return nil
}

func (layout gitLayout) present() bool { return layout.info.Path != "" }

func (layout gitLayout) verify(project *os.Root) (err error) {
	defer func() {
		if bindingErr := verifyGitProject(project); bindingErr != nil {
			err = bindingErr
		}
	}()
	held, err := rootTransactionInfo(project, ".")
	if err != nil {
		return gitMetadata(gitVerifyOperation, gitWorktree, "", err)
	}
	if !layout.project.matches(held) {
		return gitMetadata(gitVerifyOperation, gitWorktree, gitChanged, nil)
	}
	if err := verifyGitProjectBinding(held, layout.project.path); err != nil {
		return err
	}
	return layout.verifyAnchors()
}

func (layout gitLayout) verifyAnchors() error {
	if err := layout.marker.verify(); err != nil {
		return err
	}
	for _, anchor := range layout.anchors {
		if err := anchor.verify(); err != nil {
			return err
		}
	}
	return nil
}

func (layout gitLayout) matches(current gitLayout) bool {
	if layout.project.path != current.project.path || !layout.project.matches(current.project.info) ||
		layout.marker.path != current.marker.path || !layout.marker.matches(current.marker.info) ||
		layout.prefix != current.prefix || layout.worktreeID != current.worktreeID || layout.commonOverride != current.commonOverride ||
		layout.private != current.private || layout.common != current.common || layout.info != current.info || len(layout.anchors) != len(current.anchors) {
		return false
	}
	for i, anchor := range layout.anchors {
		other := current.anchors[i]
		if anchor.path != other.path || anchor.component != other.component || !anchor.matches(other.info) {
			return false
		}
	}
	return true
}

func (layout gitLayout) resample(ctx context.Context, project *os.Root) error {
	if err := layout.verify(project); err != nil {
		return err
	}
	current, err := discoverGitLayout(ctx, project)
	if err != nil {
		return err
	}
	if err := layout.verify(project); err != nil {
		return err
	}
	if !layout.matches(current) {
		return gitMetadata(gitVerifyOperation, gitWorktree, gitChanged, nil)
	}
	return nil
}

var errGitInfoAbsent = errors.New("Git info directory is absent")

func requireGitLayout(ctx context.Context, project *os.Root) (gitLayout, error) {
	layout, err := discoverGitLayout(ctx, project)
	if err != nil {
		return gitLayout{}, err
	}
	if !layout.present() {
		return gitLayout{}, gitMetadata(gitDiscoverOperation, gitWorktree, gitNoWorktree, nil)
	}
	err = layout.resample(ctx, project)
	if errors.Is(err, errGitInfoAbsent) {
		return gitLayout{}, gitMetadata(gitVerifyOperation, gitExclude, gitChanged, nil)
	}
	return layout, err
}

// GitProjectPrefix returns the verified project path relative to the Git
// worktree root. The empty prefix with found=true denotes the root itself.
func GitProjectPrefix(ctx context.Context, project *os.Root) (prefix string, found bool, err error) {
	ctx = WithoutGitExclusion(ctx)
	layout, err := discoverGitLayout(ctx, project)
	if err != nil || layout.marker.info == nil {
		return "", false, err
	}
	if err := layout.resample(ctx, project); err != nil {
		return "", false, err
	}
	return layout.prefix, true, nil
}

func discoverGitLayout(ctx context.Context, project *os.Root) (gitLayout, error) {
	return discoverGitLayoutWithEnv(ctx, project, os.Environ())
}

func discoverGitLayoutWithEnv(ctx context.Context, project *os.Root, environment []string) (_ gitLayout, err error) {
	if err := verifyGitProject(project); err != nil {
		return gitLayout{}, err
	}
	defer func() {
		if bindingErr := verifyGitProject(project); bindingErr != nil {
			err = bindingErr
		}
	}()
	physical, err := filepath.EvalSymlinks(project.Name())
	if err == nil {
		physical, err = filepath.Abs(physical)
	}
	if err != nil {
		return gitLayout{}, gitMetadata(gitDiscoverOperation, gitWorktree, "", err)
	}
	held, err := rootTransactionInfo(project, ".")
	if err != nil {
		return gitLayout{}, gitMetadata(gitDiscoverOperation, gitWorktree, "", err)
	}
	if err := verifyGitProjectBinding(held, physical); err != nil {
		return gitLayout{}, err
	}
	if err := ctx.Err(); err != nil {
		return gitLayout{}, gitMetadata(gitDiscoverOperation, gitWorktree, "", err)
	}
	var explicit, commonOverride bool
	var ceilings, acrossSetting string
	for _, variable := range environment {
		key, value, _ := strings.Cut(variable, "=")
		switch key {
		case "GIT_DIR":
			explicit = true
		case "GIT_COMMON_DIR":
			commonOverride = true
		case "GIT_CEILING_DIRECTORIES":
			ceilings = value
		case "GIT_DISCOVERY_ACROSS_FILESYSTEM":
			acrossSetting = value
		}
	}
	var observed gitAnchor
	var probeDirectory, ceiling string
	var device uint64
	across, valid := gitDiscoveryAcrossFilesystems(acrossSetting)
	// Explicit Git selection does not search ancestors. Let Git report an
	// invalid discovery setting without making observations under a guess.
	probe := !explicit && valid
	if probe {
		if !across {
			var ok bool
			device, _, ok = filesystemIdentity(held)
			if !ok {
				return gitLayout{}, gitMetadata(gitDiscoverOperation, gitWorktree, gitUnknown, nil)
			}
		}
		probeDirectory, ceiling, err = gitDiscoveryProbePaths(ctx, physical, ceilings, held)
		if err != nil {
			return gitLayout{}, err
		}
		observed, err = enclosingGitMarker(probeDirectory, ceiling, across, device)
		if err != nil {
			return gitLayout{}, err
		}
	}
	command, ctx, cancel := newInspectionGitCommand(ctx, project.Name(),
		"rev-parse", "--show-toplevel", "--show-prefix", "--absolute-git-dir", "--git-common-dir", "--git-path", "info/exclude")
	defer cancel()
	command.Env = environment
	output, err := runPreparedInspectionGit(ctx, command, gitDiscoverOperation)
	var metadata *GitMetadataError
	if errors.As(err, &metadata) {
		switch metadata.reason {
		case gitCanceled, gitDeadline, gitPipeStall:
			return gitLayout{}, err
		}
	}
	if observed.info != nil {
		if bindingErr := observed.verify(); bindingErr != nil {
			return gitLayout{}, bindingErr
		}
		if observed.info.IsDir() {
			// Git may skip metadata it cannot search or read and select an
			// outer checkout. Confirm denial without interpreting HEAD.
			path := filepath.Join(observed.path, "HEAD")
			info, accessErr := namedTransactionLstat(path)
			if accessErr == nil && info.Mode().IsRegular() {
				file, openErr := os.OpenFile(path, os.O_RDONLY|noFollowFlags, 0)
				if openErr == nil {
					file.Close()
				} else if errors.Is(openErr, os.ErrPermission) {
					current, statErr := namedTransactionLstat(path)
					head := gitAnchor{path, gitMarker, info}
					if statErr == nil && head.matches(current) {
						accessErr = openErr
					}
				}
			}
			if bindingErr := observed.verify(); bindingErr != nil {
				return gitLayout{}, bindingErr
			}
			if errors.Is(accessErr, os.ErrPermission) {
				return gitLayout{}, gitMetadata(gitDiscoverOperation, gitMarker, "", accessErr)
			}
			if metadata != nil && metadata.reason == gitNoWorktree {
				reason := gitInvalid
				if errors.Is(accessErr, os.ErrNotExist) {
					reason = gitMissing
				}
				return gitLayout{}, gitMetadata(gitDiscoverOperation, gitMarker, reason, metadata.cause)
			}
		} else if metadata != nil && metadata.reason == gitInvalid && metadata.component == gitWorktree {
			var exit *exec.ExitError
			if errors.As(err, &exit) && bytes.HasPrefix(exit.Stderr, []byte("fatal: not a git repository: ")) {
				return gitLayout{}, gitMetadata(gitDiscoverOperation, gitMarker, gitInvalid, metadata.cause)
			}
		}
	}
	if err != nil {
		if probe && observed.info == nil && metadata != nil && (metadata.reason == gitNoWorktree || metadata.reason == gitBare || metadata.reason == gitNoCommand) {
			// Standalone realization has never required Git. Check again
			// before relying on that initial absence.
			marker, probeErr := enclosingGitMarker(probeDirectory, ceiling, across, device)
			if probeErr != nil {
				return gitLayout{}, probeErr
			}
			if marker.info == nil {
				return gitLayout{}, nil
			}
			return gitLayout{}, gitMetadata(gitVerifyOperation, gitMarker, gitChanged, err)
		}
		return gitLayout{}, err
	}

	paths := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	if len(paths) != 5 || !filepath.IsAbs(paths[0]) || !filepath.IsAbs(paths[2]) || paths[3] == "" || paths[4] == "" ||
		strings.ContainsAny(string(output), "\x00\r") {
		return gitLayout{}, gitMetadata(gitDiscoverOperation, gitWorktree, gitInvalid, nil)
	}
	worktree, prefix := paths[0], paths[1]
	if !validGitProjectPrefix(prefix) {
		return gitLayout{}, gitMetadata(gitDiscoverOperation, gitWorktree, gitInvalid, nil)
	}
	gitDirectory := filepath.Join(worktree, prefix)
	reported, err := namedTransactionStat(gitDirectory)
	if err != nil {
		return gitLayout{}, gitMetadata(gitVerifyOperation, gitWorktree, "", err)
	}
	if !sameTransactionFile(held, reported) {
		return gitLayout{}, gitMetadata(gitVerifyOperation, gitWorktree, gitChanged, nil)
	}
	layout := gitLayout{prefix: prefix, project: gitAnchor{physical, gitWorktree, held}}
	layout.marker = gitAnchor{path: filepath.Join(worktree, ".git"), component: gitMarker}
	layout.marker.info, err = readGitMarker(layout.marker.path)
	if err != nil {
		return gitLayout{}, err
	}
	if observed.path == layout.marker.path && !observed.matches(layout.marker.info) {
		return gitLayout{}, gitMetadata(gitVerifyOperation, gitMarker, gitChanged, nil)
	}

	absolute := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		// Relative Git answers are based on its physical working directory.
		return filepath.Join(gitDirectory, path)
	}
	var identity os.FileInfo
	layout.private, identity, err = layout.directory(absolute(paths[2]), gitPrivateDir)
	if err != nil {
		return gitLayout{}, err
	}
	layout.common, _, err = layout.directory(absolute(paths[3]), gitCommonDir)
	if err != nil {
		return gitLayout{}, err
	}
	var absentInfo error
	layout.commonOverride = commonOverride
	if !skipsGitExclusion(ctx) {
		exclude := absolute(paths[4])
		if filepath.ToSlash(filepath.Clean(paths[4])) != filepath.ToSlash(paths[4]) || filepath.Base(exclude) != gitExcludeName || filepath.Base(filepath.Dir(exclude)) != "info" {
			return gitLayout{}, gitMetadata(gitDiscoverOperation, gitExclude, gitInvalid, nil)
		}
		infoDir := filepath.Dir(exclude)
		layout.info, _, err = layout.directory(infoDir, gitExclude)
		if errors.Is(err, os.ErrNotExist) {
			// Git templates are optional. Distinguish an absent directory
			// from a dangling link, and verify its absence with the layout.
			if _, statErr := namedTransactionLstat(infoDir); errors.Is(statErr, os.ErrNotExist) {
				layout.anchors = append(layout.anchors, gitAnchor{path: infoDir, component: gitExclude})
				absentInfo = gitMetadata(gitDiscoverOperation, gitExclude, gitMissing, errors.Join(errGitInfoAbsent, err))
			}
		}
		if err != nil && absentInfo == nil {
			return gitLayout{}, err
		}
	}
	// Git may select an independent common directory for a primary checkout.
	// A linked registration has a commondir file, even with that override.
	marker := gitAnchor{path: filepath.Join(layout.private.Path, "commondir"), component: gitCommonMarker}
	marker.info, err = marker.read()
	if errors.Is(err, os.ErrNotExist) {
		expected := filepath.Dir(layout.private.Path) == filepath.Join(layout.common.Path, "worktrees") ||
			!commonOverride && layout.private.Path != layout.common.Path
		if commonOverride && !expected {
			// An override can point away from the actual registration's
			// common directory. Its backlink still denotes a linked slot.
			_, backlinkErr := namedTransactionLstat(filepath.Join(layout.private.Path, "gitdir"))
			if backlinkErr != nil && !errors.Is(backlinkErr, os.ErrNotExist) {
				return gitLayout{}, gitMetadata(gitDiscoverOperation, gitRegistration, "", backlinkErr)
			}
			expected = backlinkErr == nil
		}
		if expected {
			return gitLayout{}, gitMetadata(gitDiscoverOperation, gitCommonMarker, "", err)
		}
	} else if err != nil {
		return gitLayout{}, gitMetadata(gitDiscoverOperation, gitCommonMarker, "", err)
	}
	layout.anchors = append(layout.anchors, marker)
	layout.linked = marker.info != nil
	if layout.linked {
		identity = marker.info
	}
	layout.worktreeID, err = gitWorktreeIdentity(layout.private.Path, layout.linked, identity)
	if err != nil {
		return gitLayout{}, err
	}
	if err := layout.verify(project); err != nil {
		return gitLayout{}, err
	}
	return layout, absentInfo
}

func readGitMarker(path string) (os.FileInfo, error) {
	info, err := namedTransactionLstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, gitMetadata(gitDiscoverOperation, gitMarker, "", err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, gitMetadata(gitDiscoverOperation, gitMarker, gitInvalid, nil)
	}
	return info, nil
}

func gitDiscoveryProbePaths(ctx context.Context, directory, entries string, held os.FileInfo) (string, string, error) {
	var probeDirectory, nearest string
	literal := false
	for entry := range strings.SplitSeq(entries, string(os.PathListSeparator)) {
		if entry == "" {
			// Git stops resolving symlinks after the first empty entry.
			literal = true
			continue
		}
		if !filepath.IsAbs(entry) {
			continue
		}
		if !literal {
			var err error
			entry, err = filepath.EvalSymlinks(entry)
			if err != nil {
				// Git ignores entries it cannot canonicalize.
				continue
			}
		}
		if probeDirectory == "" {
			// Git compares ceilings against getcwd's physical spelling.
			// EvalSymlinks alone can preserve a case alias supplied by the user.
			var err error
			probeDirectory, err = physicalGitDirectory(ctx, directory)
			if err != nil {
				return "", "", projectAccessError(gitProjectAccessOperation, err, gitProjectAccessGuidance)
			}
			if !filepath.IsAbs(probeDirectory) {
				return "", "", projectAccessError(gitProjectAccessOperation, errors.New("physical working directory is not absolute"), gitProjectAccessGuidance)
			}
			if err := verifyGitProjectBinding(held, probeDirectory); err != nil {
				return "", "", err
			}
		}
		prefix := strings.TrimSuffix(entry, string(filepath.Separator)) + string(filepath.Separator)
		if len(prefix) > len(nearest) && len(probeDirectory) > len(prefix) && strings.HasPrefix(probeDirectory, prefix) {
			nearest = prefix
		}
	}
	if len(nearest) > 1 {
		nearest = strings.TrimSuffix(nearest, string(filepath.Separator))
	}
	if probeDirectory == "" {
		probeDirectory = directory
	}
	return probeDirectory, nearest, nil
}

func gitDiscoveryAcrossFilesystems(value string) (across, valid bool) {
	switch strings.ToLower(value) {
	case "true", "yes", "on":
		return true, true
	case "", "false", "no", "off":
		return false, true
	}
	// Git also accepts signed C-style integers with optional k/m/g suffixes.
	value = strings.TrimLeft(value, " \t\n\v\f\r")
	bits := 32
	if len(value) != 0 {
		switch value[len(value)-1] {
		case 'k', 'K':
			bits -= 10
		case 'm', 'M':
			bits -= 20
		case 'g', 'G':
			bits -= 30
		}
	}
	if bits != 32 {
		value = value[:len(value)-1]
	}
	unsigned := strings.ToLower(strings.TrimLeft(value, "+-"))
	if strings.Contains(value, "_") || strings.HasPrefix(unsigned, "0b") || strings.HasPrefix(unsigned, "0o") {
		return false, false
	}
	number, err := strconv.ParseInt(value, 0, bits)
	return number != 0 && err == nil, err == nil
}

// Observe the nearest applicable marker, without selecting a Git layout.
func enclosingGitMarker(directory, ceiling string, across bool, device uint64) (gitAnchor, error) {
	for {
		path := filepath.Join(directory, ".git")
		info, err := readGitMarker(path)
		if err != nil || info != nil {
			return gitAnchor{path, gitMarker, info}, err
		}
		parent := filepath.Dir(directory)
		if parent == directory || parent == ceiling {
			return gitAnchor{}, nil
		}
		if !across {
			info, err := namedTransactionStat(parent)
			if err != nil {
				return gitAnchor{}, gitMetadata(gitDiscoverOperation, gitWorktree, "", err)
			}
			parentDevice, _, ok := filesystemIdentity(info)
			if !ok {
				return gitAnchor{}, gitMetadata(gitDiscoverOperation, gitWorktree, gitUnknown, nil)
			}
			if parentDevice != device {
				return gitAnchor{}, nil
			}
		}
		directory = parent
	}
}

func (layout *gitLayout) directory(path string, component gitComponent) (gitFenceDirectory, os.FileInfo, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return gitFenceDirectory{}, nil, gitMetadata(gitDiscoverOperation, component, "", err)
	}
	info, err := namedTransactionStat(canonical)
	if err != nil {
		return gitFenceDirectory{}, nil, gitMetadata(gitDiscoverOperation, component, "", err)
	}
	device, inode, ok := filesystemIdentity(info)
	identity := gitFenceDirectory{canonical, device, inode}
	if !ok || !info.IsDir() || !validFenceDirectory(identity) {
		return gitFenceDirectory{}, nil, gitMetadata(gitDiscoverOperation, component, gitInvalid, nil)
	}
	layout.anchors = append(layout.anchors, gitAnchor{path, component, info})
	return identity, info, nil
}

func validGitProjectPrefix(prefix string) bool {
	if prefix == "" {
		return true
	}
	subdir, ok := strings.CutSuffix(prefix, "/")
	return ok && !strings.ContainsAny(subdir, "\x00\r\n") && filepath.IsLocal(subdir) &&
		filepath.ToSlash(filepath.Clean(subdir)) == subdir && subdir != "."
}

func gitWorktreeIdentity(private string, linked bool, info os.FileInfo) (string, error) {
	identity, ok := gitWorktreeFileIdentity(info)
	if linked {
		// Git rewrites gitdir on move but not commondir. Its identity and
		// write time distinguish a reused administrative directory name.
		if !ok || !info.Mode().IsRegular() {
			return "", gitMetadata(gitVerifyOperation, gitCommonMarker, gitInvalid, nil)
		}
		return linkedWorktreeIdentity(filepath.Base(private), identity, info.ModTime().UnixNano()), nil
	}
	if !ok || !info.IsDir() {
		return "", gitMetadata(gitVerifyOperation, gitPrivateDir, gitInvalid, nil)
	}
	return "primary:" + identity, nil
}

func linkedWorktreeIdentity(name, identity string, stamp int64) string {
	return fmt.Sprintf("linked:%s:%s:%d", name, identity, stamp)
}

func (layout gitLayout) verifyExclusion(project *os.Root, root *os.Root) error {
	if err := layout.verify(project); err != nil {
		return err
	}
	const operation = "verify opened Git exclusion directory"
	info, err := rootTransactionInfo(root, ".")
	if err != nil {
		return gitMetadata(operation, gitExclude, "", err)
	}
	named, err := namedTransactionStat(layout.info.Path)
	if err != nil {
		return gitMetadata(operation, gitExclude, "", err)
	}
	if root.Name() != layout.info.Path || !layout.info.matches(info) || !sameTransactionFile(info, named) {
		return gitMetadata(operation, gitExclude, gitChanged, nil)
	}
	return nil
}

func (layout gitLayout) openExclusion(project *os.Root) (*os.Root, error) {
	if err := layout.verify(project); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(layout.info.Path)
	if err != nil {
		if bindingErr := verifyGitProject(project); bindingErr != nil {
			return nil, bindingErr
		}
		return nil, gitMetadata("open Git exclusion directory", gitExclude, "", err)
	}
	if err := layout.verifyExclusion(project, root); err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return root, nil
}

func openGitExclusion(ctx context.Context, project *os.Root, layout gitLayout, claim *gitExclusionClaim) (*os.Root, error) {
	if claim == nil {
		return layout.openExclusion(project)
	}
	if err := claim.acquire(ctx, project, layout, ""); err != nil {
		return nil, err
	}
	return claim.root, nil
}
