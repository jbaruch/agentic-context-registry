package realize

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const (
	gitExcludeName               = "exclude"
	gitExcludePath               = ".git/info/exclude"
	excludeBegin                 = "# BEGIN ACR GENERATED OUTPUTS"
	excludeEnd                   = "# END ACR GENERATED OUTPUTS"
	nestedExcludeBegin           = "# BEGIN ACR PROJECT OUTPUTS "
	nestedExcludeEnd             = "# END ACR PROJECT OUTPUTS "
	worktreeExcludeBegin         = "# BEGIN ACR WORKTREE OUTPUTS v1 "
	worktreeExcludeEnd           = "# END ACR WORKTREE OUTPUTS v1 "
	gitInspectionTimeout         = 5 * time.Second
	gitInspectionDiagnosticLimit = 32 << 10
)

type gitContext struct {
	enabled bool
	tracked map[string]bool
	layout  gitLayout
}

type gitInspector interface {
	Inspect(ctx context.Context, project *os.Root, targets []string) (gitContext, error)
}

type commandGitInspector struct{}

type trackedRealizationKey struct{}

// WithoutGitExclusion carries the tracked-project policy through planning and
// recovery while leaving Git index inspection available for ownership checks.
func WithoutGitExclusion(ctx context.Context) context.Context {
	return context.WithValue(ctx, trackedRealizationKey{}, true)
}

type retiredCopiesKey struct{}

// WithRetiredCopies lets the planner delete these tracked generated files
// when they still match their record, as it deletes untracked ones. A tracked
// realization uses it for skill copies its layout no longer writes.
func WithRetiredCopies(ctx context.Context, paths map[string]bool) context.Context {
	return context.WithValue(ctx, retiredCopiesKey{}, paths)
}

func retiredCopies(ctx context.Context) map[string]bool {
	paths, _ := ctx.Value(retiredCopiesKey{}).(map[string]bool)
	return paths
}

func skipsGitExclusion(ctx context.Context) bool {
	return ctx.Value(trackedRealizationKey{}) == true
}

func (commandGitInspector) Inspect(ctx context.Context, project *os.Root, targets []string) (gitContext, error) {
	if len(targets) == 0 {
		return inspectGit(ctx, project, gitIndexOperation)
	}
	args := append([]string{"--literal-pathspecs", "ls-files", "-z", "--"}, targets...)
	return inspectGit(ctx, project, gitIndexOperation, args...)
}

func inspectGit(ctx context.Context, project *os.Root, action string, args ...string) (gitContext, error) {
	layout, err := discoverGitLayout(ctx, project)
	if err != nil || layout.project.info == nil {
		return gitContext{}, err
	}
	var output []byte
	var indexErr error
	if len(args) != 0 {
		output, indexErr = RunInspectionGit(ctx, project.Name(), action, args...)
	}
	if err := verifyGitProject(project); err != nil {
		return gitContext{}, err
	}
	if errors.Is(indexErr, context.Canceled) || errors.Is(indexErr, context.DeadlineExceeded) || errors.Is(indexErr, exec.ErrWaitDelay) {
		return gitContext{}, indexErr
	}
	if err := layout.resample(ctx, project); err != nil {
		return gitContext{}, err
	}
	if indexErr != nil {
		return gitContext{}, indexErr
	}
	result := gitContext{enabled: true, layout: layout, tracked: make(map[string]bool)}
	for _, target := range bytes.Split(output, []byte{0}) {
		if len(target) != 0 {
			result.tracked[string(target)] = true
		}
	}
	return result, nil
}

const (
	gitProjectAccessOperation = "could not verify directory access during Git inspection"
	gitProjectAccessGuidance  = "restore access to the selected project directory or verify --project, then retry"
)

func verifyGitProject(project *os.Root) error {
	held, err := project.Stat(".")
	if err != nil {
		return projectAccessError(gitProjectAccessOperation, err, gitProjectAccessGuidance)
	}
	return verifyGitProjectBinding(held, project.Name())
}

func verifyGitProjectBinding(held os.FileInfo, name string) error {
	named, err := os.Stat(name)
	// Git layout checks can pass wrapped Windows transaction metadata.
	if err == nil && sameTransactionFile(held, named) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return projectAccessError(gitProjectAccessOperation, err, gitProjectAccessGuidance)
	}
	return projectAccessError("verify selected directory during Git inspection", errors.New("the selected path no longer names the original directory"),
		"restore the original project directory or select that same project at its current location with --project, then retry")
}

// TrackedPaths reports which of the project-relative paths Git tracks, using
// the same inspection the planner runs. A project outside a Git worktree
// tracks nothing. The planner keeps a tracked generated target on disk when it
// drops ownership; the application uses this to refuse upgrade omissions
// while allowing explicit uninstall and surface retirement.
func TrackedPaths(ctx context.Context, projectDirectory string, paths []string) (map[string]bool, error) {
	project, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return nil, WrapProjectAccessError("open project directory for Git inspection", err)
	}
	defer project.Close()
	return RootTrackedPaths(ctx, project, paths)
}

// RootTrackedPaths inspects the index for a checkout already open for realization.
func RootTrackedPaths(ctx context.Context, project *os.Root, paths []string) (map[string]bool, error) {
	state, err := (commandGitInspector{}).Inspect(ctx, project, paths)
	if err == nil && state.tracked == nil {
		return map[string]bool{}, nil
	}
	return state.tracked, err
}

// TrackedPathAliases queries only case-insensitive spellings of a reserved path.
// Unrelated hardlinks are not discoverable without scanning the entire index.
func TrackedPathAliases(ctx context.Context, project *os.Root, filename string) (map[string]bool, error) {
	state, err := inspectGit(ctx, project, gitAliasIndexOperation,
		"--no-literal-pathspecs", "--noglob-pathspecs", "ls-files", "-z", "--", ":(icase,literal)"+filename)
	return state.tracked, err
}

// PlanGitExclusionEdit brings the ledger's local Git-exclusion state in line
// with its ownership, and returns the edit that writes it.
//
// Finalization can change a target's ownership — a Markdown host left holding
// nothing but ACR's own block becomes generated-only — and a generated-only
// target that Git does not track belongs in the exclusion block. Leaving that
// to the next ordinary realization made a successful finalization hand back a
// project with pending work, so the exclusion travels in the same transaction.
//
// The returned ledger always carries correct Excluded flags. The edit is nil
// when the exclusion file already says what it should, or when the project is
// not a Git repository. Notes describe retained legacy exclusions and
// unsupported separator receipts even when no edit is needed.
func PlanGitExclusionEdit(ctx context.Context, projectDirectory string, ledger Ledger) (Ledger, *FileTransactionEdit, []TransactionNote, error) {
	project, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return Ledger{}, nil, nil, WrapProjectAccessError("open project directory for Git inspection", err)
	}
	defer project.Close()
	return planGitExclusionEdit(ctx, project, ledger, nil)
}

func planGitExclusionEdit(ctx context.Context, project *os.Root, ledger Ledger, claim *gitExclusionClaim) (Ledger, *FileTransactionEdit, []TransactionNote, error) {
	ledger = canonicalLedger(ledger)
	if skipsGitExclusion(ctx) {
		for index := range ledger.Targets {
			ledger.Targets[index].Excluded = false
		}
		return ledger, nil, nil, nil
	}
	paths := make([]string, 0, len(ledger.Targets))
	for _, target := range ledger.Targets {
		paths = append(paths, target.Path)
	}
	state, err := (commandGitInspector{}).Inspect(ctx, project, paths)
	if err != nil {
		return Ledger{}, nil, nil, err
	}
	if !state.enabled {
		for index := range ledger.Targets {
			ledger.Targets[index].Excluded = false
		}
		return ledger, nil, nil, nil
	}
	var excluded []string
	for index := range ledger.Targets {
		target := &ledger.Targets[index]
		target.Excluded = target.Ownership == OwnershipGenerated && !state.tracked[target.Path]
		if target.Excluded {
			excluded = append(excluded, target.Path)
		}
	}
	excludeRoot, err := openGitExclusion(ctx, project, state.layout, claim)
	if err != nil {
		return Ledger{}, nil, nil, err
	}
	if claim == nil {
		defer excludeRoot.Close()
	}
	snapshot, updated, change, note, err := state.planExcludeRewrite(ctx, excludeRoot, gitExcludeName, excluded, claim, false)
	if err != nil {
		return Ledger{}, nil, nil, err
	}
	if bytes.Equal(snapshot.content, updated) {
		return ledger, nil, note, nil
	}
	mode := uint32(defaultExcludeMode)
	if snapshot.exists {
		mode = uint32(snapshot.mode.Perm())
	}
	edit := &FileTransactionEdit{
		Path: gitExcludePath, Operation: "splice", After: updated, AfterMode: mode,
		GitExclusion: true, PhysicalRoot: state.layout.info.Path, PhysicalPath: gitExcludeName, layout: state.layout,
		exclusionChange: change,
	}
	if snapshot.exists {
		edit.Before = snapshot.content
		edit.BeforeMode = mode
	} else {
		edit.BeforeAbsent = true
	}
	return ledger, edit, note, nil
}

func newInspectionGitCommand(ctx context.Context, root string, args ...string) (*exec.Cmd, context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, gitInspectionTimeout)
	command := exec.CommandContext(ctx, inspectionGitExecutable, append([]string{"-C", root, "-c", "core.fsmonitor=false"}, args...)...)
	return command, ctx, cancel
}

// ParseCheckIgnore parses one verbose NUL-delimited Git ignore record.
func ParseCheckIgnore(output []byte) (source, line string, ignores, ok bool) {
	fields := strings.SplitN(string(output), "\x00", 5)
	if len(fields) != 5 || fields[4] != "" {
		return "", "", false, false
	}
	return fields[0], fields[1], !strings.HasPrefix(fields[2], "!"), true
}

// InACRExcludeBlock reports whether the 1-based line of an exclude file sits
// inside one of the blocks ACR writes there.
func InACRExcludeBlock(content []byte, line int) bool {
	inside := false
	for index, text := range strings.Split(string(content), "\n") {
		text = strings.TrimSuffix(text, "\r")
		switch {
		case strings.HasPrefix(text, "# BEGIN ACR "):
			inside = true
		case strings.HasPrefix(text, "# END ACR "):
			inside = false
		case index+1 == line:
			return inside
		}
	}
	return false
}

// RunInspectionGit runs a read-only Git query with the inspection timeout and pipe cleanup.
func RunInspectionGit(ctx context.Context, root, action string, args ...string) ([]byte, error) {
	return RunInspectionGitWithStdin(ctx, root, action, nil, args...)
}

// RunInspectionGitWithStdin runs the same bounded query with input from stdin.
func RunInspectionGitWithStdin(ctx context.Context, root, action string, stdin io.Reader, args ...string) ([]byte, error) {
	command, ctx, cancel := newInspectionGitCommand(ctx, root, args...)
	defer cancel()
	command.Stdin = stdin
	return runPreparedInspectionGit(ctx, command, action, args...)
}

func runPreparedInspectionGit(ctx context.Context, command *exec.Cmd, action string, args ...string) ([]byte, error) {
	return runInspectionGitCommand(ctx, command, action, setInspectionPipeDeadlines, args...)
}

func runInspectionGitCommand(ctx context.Context, command *exec.Cmd, action string, drain func(stdout, stderr *os.File, diagnosticReady <-chan struct{}) error, args ...string) ([]byte, error) {
	command.Env = append(command.Environ(), "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	configureInspectionGit(command)
	output, stderr, err := inspectionGitOutput(ctx, command, drain)
	if err == nil && len(args) > 0 && args[0] == "check-ignore" && len(stderr) != 0 {
		return nil, diagnostic.WithAdvice(errors.New("git check-ignore wrote to stderr: "+string(bytes.TrimSpace(stderr))), "resolve the Git warning above and retry")
	}
	if err == nil {
		return output, nil
	}
	component := gitWorktree
	if action == gitIndexOperation || action == gitAliasIndexOperation {
		component = gitIndex
	}
	return nil, gitMetadata(action, component, "", err)
}

// Own the pipes so Wait reports the Git leader's status independently of
// either pipe reaching EOF. Cmd.Output can hide ErrWaitDelay on a failed exit.
func inspectionGitOutput(ctx context.Context, command *exec.Cmd, drain func(stdout, stderr *os.File, diagnosticReady <-chan struct{}) error) ([]byte, []byte, error) {
	stdout, outWriter, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer stdout.Close()
	stderr, errWriter, err := os.Pipe()
	if err != nil {
		return nil, nil, errors.Join(err, outWriter.Close())
	}
	defer stderr.Close()
	command.Stdout, command.Stderr = outWriter, errWriter
	startErr := command.Start()
	pipeErr := errors.Join(outWriter.Close(), errWriter.Close())
	if startErr != nil {
		return nil, nil, errors.Join(startErr, pipeErr, ctx.Err())
	}

	var output, diagnostic bytes.Buffer
	outDone, errDone := make(chan error, 1), make(chan error, 1)
	diagnosticReady := make(chan struct{})
	go func() {
		_, err := io.Copy(&output, stdout)
		outDone <- err
	}()
	go func() {
		// Keep the diagnostic prefix without letting stderr grow unbounded.
		_, err := io.Copy(&diagnostic, io.LimitReader(stderr, gitInspectionDiagnosticLimit))
		close(diagnosticReady)
		if err == nil {
			_, err = io.Copy(io.Discard, stderr)
		}
		errDone <- err
	}()

	waitErr := command.Wait()
	// CommandContext stops watching once Wait returns, even if a helper
	// still holds a pipe. Keep watching until both readers finish.
	kill := func() error {
		err := command.Cancel()
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	killed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { killed <- kill() })
	if err := drain(stdout, stderr, diagnosticReady); err != nil {
		pipeErr = errors.Join(pipeErr, err, stdout.Close(), stderr.Close())
	}
	readErr := readInspectionPipes(ctx, stdout, stderr, outDone, errDone)
	stopped := stop()
	ctxErr := ctx.Err()
	if errors.Is(readErr, os.ErrDeadlineExceeded) {
		readErr = exec.ErrWaitDelay
	}
	timedOut := errors.Is(readErr, exec.ErrWaitDelay)
	var killErr error
	if !stopped {
		killErr = <-killed
	} else if ctxErr != nil || timedOut {
		killErr = kill()
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		exitErr.Stderr = diagnostic.Bytes()
	}
	return output.Bytes(), diagnostic.Bytes(), errors.Join(waitErr, pipeErr, readErr, ctxErr, killErr)
}

// separator is a validated byte offset plus one. Zero means no proof.
func (state gitContext) rewriteExclude(content []byte, targets []string, separator int) ([]byte, int, *TransactionNote, error) {
	legacyBegin, legacyEnd := state.legacyExcludeMarkers()
	legacyStart, _, err := gitExcludeBlock(content, legacyBegin, legacyEnd)
	if err != nil {
		return nil, 0, nil, err
	}
	var note *TransactionNote
	if legacyStart >= 0 {
		retained := state.retainedExclusionNote(string(legacyBegin), string(legacyEnd))
		note = &retained
	}
	begin, end := ownedExcludeMarkers(state.layout.worktreeID, state.layout.prefix)
	blockStart, blockEnd, err := gitExcludeBlock(content, begin, end)
	if err != nil {
		return nil, 0, nil, err
	}
	if blockStart < 0 && len(targets) == 0 {
		return content, separator, note, nil
	}

	sort.Strings(targets)
	var block []byte
	if len(targets) != 0 {
		var builder strings.Builder
		builder.Write(begin)
		builder.WriteByte('\n')
		if state.layout.linked {
			builder.WriteString(encodeWorktreeOwner(state.layout.worktreeID, state.layout.prefix, state.layout.exclusionRepositoryID()))
			builder.WriteByte('\n')
		}
		for _, target := range targets {
			builder.WriteString(gitExcludePattern(state.layout.prefix + target))
			builder.WriteByte('\n')
		}
		builder.Write(end)
		builder.WriteByte('\n')
		block = []byte(builder.String())
	}

	if blockStart < 0 {
		result := append([]byte(nil), content...)
		if len(content) != 0 && content[len(content)-1] != '\n' {
			result = append(result, '\n')
			separator = len(result)
		}
		return append(result, block...), separator, note, nil
	}
	result, separator := spliceExcludeBlock(content, block, blockStart, blockEnd, separator)
	return result, separator, note, nil
}

func encodeWorktreeOwner(id, prefix, repository string) string {
	owner := id + "\x00" + prefix + "\x00" + repository
	return worktreeOwnerComment + base64.RawStdEncoding.EncodeToString([]byte(owner))
}

func (state gitContext) legacyExcludeBlock(content []byte) (int, int, error) {
	begin, end := state.legacyExcludeMarkers()
	return gitExcludeBlock(content, begin, end)
}

func (state gitContext) legacyExcludeMarkers() ([]byte, []byte) {
	begin, end := excludeBegin, excludeEnd
	if state.layout.prefix != "" {
		scope := "[" + url.PathEscape(state.layout.prefix) + "]"
		begin, end = nestedExcludeBegin+scope, nestedExcludeEnd+scope
	}
	return []byte(begin), []byte(end)
}

func (state gitContext) retainedExclusionNote(begin, end string) TransactionNote {
	filename := filepath.Join(state.layout.info.Path, gitExcludeName)
	return TransactionNote{Code: "ambiguous_legacy_git_exclusion", Path: gitExcludePath,
		Message: fmt.Sprintf("Recover pending journals in their owning projects.\nRun full realization in every registered worktree and nested project that may own this block.\nOnly if no registered owner remains and no ACR command is running, delete the lines from '%s' through '%s' (inclusive) in '%s'.", begin, end, filename)}
}

func ownedExcludeMarkers(worktreeID, prefix string) ([]byte, []byte) {
	scope := "[" + contentHash([]byte(worktreeID+"\x00"+prefix)) + "]"
	return []byte(worktreeExcludeBegin + scope), []byte(worktreeExcludeEnd + scope)
}

func spliceExcludeBlock(content, block []byte, start, end, separator int) ([]byte, int) {
	result := append([]byte(nil), content[:start]...)
	result = append(result, block...)
	result = append(result, content[end:]...)
	switch {
	case separator > end:
		separator += len(block) - (end - start)
	case separator > start:
		separator = 0 // The splice removed that byte, not one that looks like it.
	}
	if separator != 0 && separator == len(result) {
		return result[:separator-1], 0
	}
	return result, separator
}

func gitExcludeBlock(content, begin, end []byte) (int, int, error) {
	beginIndex := bytes.Index(content, begin)
	endIndex := bytes.Index(content, end)
	if beginIndex >= 0 && bytes.Contains(content[beginIndex+len(begin):], begin) || endIndex >= 0 && bytes.Contains(content[endIndex+len(end):], end) {
		return 0, 0, &gitExcludeMarkerError{"duplicate ACR marker blocks", "keep one block and retry"}
	}
	if beginIndex < 0 && endIndex < 0 {
		return -1, -1, nil
	}
	if beginIndex < 0 || endIndex < beginIndex+len(begin) {
		return 0, 0, &gitExcludeMarkerError{"an incomplete ACR marker block", "repair or remove the markers and retry"}
	}
	if !completeMarkerLine(content, beginIndex, len(begin)) || !completeMarkerLine(content, endIndex, len(end)) {
		return 0, 0, &gitExcludeMarkerError{"ACR marker text outside complete lines", "remove the ambiguous text and retry"}
	}
	body := content[beginIndex+len(begin) : endIndex]
	if bytes.Contains(body, []byte("\n# BEGIN ACR ")) || bytes.Contains(body, []byte("\n# END ACR ")) {
		return 0, 0, &gitExcludeMarkerError{"overlapping ACR marker blocks", "separate the blocks and retry"}
	}
	blockEnd := endIndex + len(end)
	if blockEnd < len(content) && content[blockEnd] == '\r' {
		blockEnd++
	}
	if blockEnd < len(content) && content[blockEnd] == '\n' {
		blockEnd++
	}
	return beginIndex, blockEnd, nil
}

func completeMarkerLine(content []byte, index, length int) bool {
	lineStart := index == 0 || content[index-1] == '\n'
	after := index + length
	lineEnd := after == len(content) || content[after] == '\n' || content[after] == '\r' && after+1 < len(content) && content[after+1] == '\n'
	return lineStart && lineEnd
}

func gitExcludePattern(target string) string {
	var builder strings.Builder
	builder.WriteByte('/')
	for _, character := range target {
		if strings.ContainsRune("\\?*[]!# ", character) {
			builder.WriteByte('\\')
		}
		builder.WriteRune(character)
	}
	return builder.String()
}
