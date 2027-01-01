package setupapp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const skillReceipt = ".acr-skill-hashes"

var skillNames = []string{"SKILL.md", "references/cli.md"}
var skillDirectories = []string{".", "references"}

type skillFile struct {
	Path       string `json:"path"`
	Action     string `json:"action"`
	Owned      bool   `json:"owned"`
	Unreadable bool   `json:"unreadable,omitempty"`
}

type skillPlan struct {
	agents             []string
	conflictPath       string
	editSummary        string
	personalHash       string
	backupName         string
	editedHash         string
	approvedHash       string
	base, path, status string
	invocation         cli.Invocation
	files              []skillFile
	setupRecommended   bool
	existed            bool
	hashes             skillHashes
	// discard holds only known regular files with their verified hashes.
	discard map[string]string
	writes  map[string]string
}

func digest(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

// The last two slots bind the skill root and references directory to their
// filesystem identities. A v1 receipt supplies only the first two slots.
type skillHashes [4]string

func emptyHashes() skillHashes { return skillHashes{"-", "-", "-", "-"} }

func encodeHashes(header string, fields []string) string {
	body := header + "\n" + strings.Join(fields, "\n") + "\n"
	return body + digest(body) + "\n"
}

func (h skillHashes) encode() string {
	return encodeHashes("ACR skill hashes schema_version=2", h[:])
}

func directoryHash(root *os.Root, path string) string {
	if token := realize.DirectoryIdentityToken(root, path); token != "" {
		return digest(token)
	}
	return "-"
}

func readReceipt(root *os.Root) (skillHashes, string, error) {
	empty := emptyHashes()
	info, err := root.Lstat(skillReceipt)
	if errors.Is(err, os.ErrNotExist) || err == nil && (!info.Mode().IsRegular() || info.Size() > 384) {
		return empty, "", nil
	}
	if err != nil {
		return empty, "", err
	}
	data, err := root.ReadFile(skillReceipt)
	if err != nil {
		return empty, "", err
	}
	fields := strings.Split(string(data), "\n")
	switch {
	case len(fields) == 5 && fields[0] == "ACR skill hashes schema_version=1":
	case len(fields) == 7 && fields[0] == "ACR skill hashes schema_version=2":
	default:
		return empty, "", nil
	}
	values := fields[1 : len(fields)-2]
	for _, hash := range values {
		if hash != "-" {
			b, err := hex.DecodeString(hash)
			if err != nil || len(b) != sha256.Size || strings.ToLower(hash) != hash {
				return empty, "", nil
			}
		}
	}
	if string(data) != encodeHashes(fields[0], values) {
		return empty, "", nil
	}
	hashes := empty
	copy(hashes[:], values)
	return hashes, string(data), nil
}

func (p *skillPlan) changes() bool {
	return p.conflictPath == "" && slices.ContainsFunc(p.files, func(file skillFile) bool {
		return file.Action != "keep"
	})
}

// User and project aliases share the same directory lock, released on exit.
func (p *skillPlan) lockSkills(ctx context.Context, root *os.Root) (func() error, error) {
	parent := filepath.Dir(p.path)
	info, err := root.Lstat(parent)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, skillSymlink(filepath.Join(root.Name(), parent))
	}
	dir, err := root.OpenRoot(parent)
	if err != nil {
		return nil, err
	}
	claim, err := realize.ClaimRootProjectContext(ctx, dir)
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return func() error { return errors.Join(claim.Close(), dir.Close()) }, nil
}

func (p *skillPlan) inspect(ctx context.Context, inv cli.Invocation, markdown, reference string) (err error) {
	p.invocation = inv
	return p.withSkillParent(ctx, func(root *os.Root) error {
		return p.planAt(root, markdown, reference)
	})
}

// Recheck the user's copy under the setup lock and never overwrite a prior backup.
func (p *skillPlan) savePersonal(ctx context.Context, markdown, reference string) error {
	return p.withSkillParent(ctx, func(root *os.Root) error {
		if root == nil {
			return os.ErrNotExist
		}
		entry := filepath.Join(p.path, "SKILL.md")
		if err := verifySkillFile(root, entry, p.personalHash); err != nil {
			return err
		}
		if err := publishSkillFile(root, entry, filepath.Join(p.path, p.backupName)); err != nil {
			return diagnostic.WithAdvice(err, "move SKILL.md to an unused path and run acr skill setup again")
		}
		*p = skillPlan{base: p.base, path: p.path, agents: p.agents, invocation: p.invocation}
		return p.planAt(root, markdown, reference)
	})
}

func (p *skillPlan) withSkillParent(ctx context.Context, visit func(*os.Root) error) (err error) {
	root, err := os.OpenRoot(p.base)
	if errors.Is(err, os.ErrNotExist) {
		if info, e := os.Lstat(p.base); e == nil && info.Mode()&os.ModeSymlink != 0 {
			return diagnostic.WithAdvice(err, fmt.Sprintf("repair the symlink at %s so it points to an existing directory", p.base))
		} else if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
	} else if err != nil {
		return diagnostic.WithAdvice(err, fmt.Sprintf("ensure %s points to an accessible directory", p.base))
	}
	if root == nil {
		return visit(nil)
	}
	defer root.Close()
	unlock, err := p.lockSkills(ctx, root)
	if errors.Is(err, os.ErrNotExist) {
		return visit(nil)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	return visit(root)
}

func (p *skillPlan) planAt(root *os.Root, markdown, reference string) error {
	path := p.path
	if root != nil && !p.invocation.DryRun {
		if err := p.cleanSkillStages(root); err != nil {
			return err
		}
	}
	p.status = "missing"
	setup := p.invocation.Subcommand == "setup"
	desired := []string{markdown, reference}
	entries := map[string]installedSkillFile{}
	var installed *os.Root
	if root != nil {
		info, err := root.Lstat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if info != nil {
			p.existed = true
			if info.Mode()&os.ModeSymlink != 0 {
				return skillSymlink(filepath.Join(root.Name(), path))
			}
			if !info.IsDir() {
				p.status = "foreign"
				p.files = []skillFile{{Path: ".", Action: "keep"}}
				if setup {
					p.conflictPath = "."
				}
				return nil
			}
			installed, err = root.OpenRoot(path)
			if err != nil {
				return err
			}
			defer installed.Close()
			if err = readSkillEntries(installed, ".", entries); err != nil {
				return err
			}
		}
	}
	if entries[skillReceipt].FileMode&os.ModeSymlink != 0 {
		p.status = "blocked"
		p.conflictPath = skillReceipt
		p.reportPersonalEntries(entries)
		return nil
	}
	hashes := emptyHashes()
	var record string
	if installed != nil {
		var err error
		hashes, record, err = readReceipt(installed)
		if err != nil {
			return err
		}
	}
	_, hasReceipt := entries[skillReceipt]
	for name, entry := range entries {
		if entry.unreadable {
			continue
		}
		file, err := classifySkillFile(installed, name, entry.FileMode, desired, hashes, hasReceipt)
		if err != nil {
			return err
		}
		if !setup && file.FileMode&os.ModeSymlink != 0 && !personalSkillLink(name, file.FileMode) {
			return skillSymlink(filepath.Join(installed.Name(), name))
		}
		entries[name] = file
	}
	if p.invocation.Subcommand == "status" {
		if installed == nil {
			return nil
		}
		proposed := skillPlan{existed: true}
		proposed.planFiles(installed, entries, desired, hashes, record, true)
		for _, file := range proposed.files {
			if file.Action == "keep" {
				p.files = append(p.files, file)
			}
		}
		entry, ref := entries["SKILL.md"], entries["references/cli.md"]
		switch {
		case !entry.usable && ref.kind != skillAdoptable && record == "":
			p.status = "foreign"
		case record != "" && entry.usable && (entry.body != markdown || ref.body != reference):
			p.status = "outdated"
			p.setupRecommended = proposed.changes()
		case entry.kind == skillOwned && ref.kind == skillOwned && entry.body == markdown && ref.body == reference:
			p.status = "current"
		case proposed.changes():
			p.status = "incomplete"
			p.setupRecommended = true
		default:
			p.status = "unchanged"
		}
		return nil
	}
	p.planFiles(installed, entries, desired, hashes, record, setup)
	if p.personalHash != "" {
		p.backupName = "SKILL.md.personal"
		for n := 2; ; n++ {
			_, err := installed.Lstat(p.backupName)
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			p.backupName = fmt.Sprintf("SKILL.md.personal.%d", n)
		}
	}
	return nil
}

func (p *skillPlan) planFiles(installed *os.Root, entries map[string]installedSkillFile, desired []string, hashes skillHashes, record string, setup bool) {
	p.writes = map[string]string{}
	p.discard = map[string]string{}
	actions := map[string]skillFile{}

	adopted := false
	for i, name := range skillNames {
		if name == "references/cli.md" {
			if entry, ok := entries["references"]; ok && !entry.IsDir() {
				if setup {
					p.conflictPath = "references"
				}
				continue
			}
		}
		file, exists := entries[name]
		if !exists {
			if setup {
				p.writes[name] = desired[i]
				hashes[i] = digest(desired[i])
				actions[name] = skillFile{Path: name, Action: "write"}
			}
			continue
		}
		if file.kind == skillAdoptable {
			hashes[i] = file.hash
			adopted = true
		}
		owned := file.kind == skillOwned || file.kind == skillAdoptable
		switch {
		case setup && file.IsRegular() && file.body == desired[i]:
			// A kill can leave the published file ahead of the receipt.
			// Only setup can reconcile an exact match with the running bundle.
			if record != "" || file.kind == skillAdoptable {
				if file.kind != skillOwned {
					actions[name] = skillFile{Path: name, Action: "adopt"}
				}
				hashes[i] = file.hash
			} else if !owned {
				actions[name] = skillFile{Path: name, Action: "keep"}
			}
		case !owned:
			actions[name] = skillFile{Path: name, Action: "keep"}
			if !setup {
				if file.editedEntry {
					p.editedHash = file.hash
				}
				continue
			}
			if file.editedEntry {
				if p.invocation.SkillReplaceEdited || p.approvedHash == file.hash {
					p.writes[name] = desired[i]
					p.discard[name] = file.hash
					hashes[i] = digest(desired[i])
					actions[name] = skillFile{Path: name, Action: "replace"}
					continue
				}
				p.editSummary = skillDiffSummary(file.body, desired[i])
				p.editedHash = file.hash
			}
			if !file.IsRegular() || file.kind == skillEmpty || name == "SKILL.md" && !file.usable {
				p.conflictPath = name
			}
		case setup:
			p.writes[name] = desired[i]
			p.discard[name] = file.hash
			hashes[i] = digest(desired[i])
			actions[name] = skillFile{Path: name, Action: "replace", Owned: true}
		default:
			p.discard[name] = file.hash
			actions[name] = skillFile{Path: name, Action: "remove", Owned: true}
		}
	}
	for name, entry := range entries {
		if name == skillReceipt && record != "" || slices.Contains(skillNames, name) || name == "references" && entry.IsDir() {
			continue
		}
		actions[name] = skillFile{Path: name, Action: "keep"}
	}

	if !setup && record != "" {
		// A retained bundled file still needs its receipt on the next removal.
		action := "remove"
		for _, name := range skillNames {
			if actions[name].Action == "keep" {
				action = "keep"
				break
			}
		}
		actions[skillReceipt] = skillFile{Path: skillReceipt, Action: action, Owned: true}
		if action == "remove" {
			p.discard[skillReceipt] = digest(record)
		}
	}

	// Decide bottom-up: a retained child also retains its parent.
	for i := len(skillDirectories) - 1; i >= 0; i-- {
		dir := skillDirectories[i]
		entry, exists := entries[dir]
		if dir == "." {
			exists = p.existed
		} else if exists && !entry.IsDir() {
			continue
		}
		slot := &hashes[i+2]
		owned := exists && *slot != "-" && directoryHash(installed, dir) == *slot
		if !owned {
			*slot = "-"
		}
		name := dir + "/"
		switch {
		case setup && !exists:
			actions[name] = skillFile{Path: name, Action: "create"}
		case !exists:
			continue
		case !owned:
			actions[name] = skillFile{Path: name, Action: "keep"}
		case !setup:
			remove := true
			for child, action := range actions {
				if action.Action == "keep" && (dir == "." || strings.HasPrefix(child, name)) {
					remove = false
					break
				}
			}
			action := "keep"
			if remove {
				action = "remove"
			}
			actions[name] = skillFile{Path: name, Action: action, Owned: true}
		}
	}
	p.hashes = hashes
	if setup && (len(p.writes) > 0 || adopted || record != "") {
		data := hashes.encode()
		if record != data || actions["references/"].Action == "create" {
			action := "write"
			if _, occupied := entries[skillReceipt]; occupied && record == "" {
				p.conflictPath = skillReceipt
				action = "keep"
			} else if record != "" {
				action = "replace"
				p.discard[skillReceipt] = digest(record)
			}
			p.writes[skillReceipt] = data
			actions[skillReceipt] = skillFile{Path: skillReceipt, Action: action, Owned: record != ""}
		}
	}
	for _, file := range actions {
		if p.conflictPath != "" && file.Action != "keep" {
			continue
		}
		if entries[file.Path].IsDir() {
			file.Unreadable = entries[file.Path].unreadable
			file.Path += "/"
		}
		p.files = append(p.files, file)
	}
	sort.Slice(p.files, func(i, j int) bool { return p.files[i].Path < p.files[j].Path })
	if p.conflictPath != "" {
		if file := entries["SKILL.md"]; p.conflictPath == "SKILL.md" && file.hash != "" && file.kind == skillForeign {
			p.personalHash = file.hash
		}
		p.status = "foreign"
		return
	}
	if setup {
		p.status = "unchanged"
		if p.changes() {
			p.status = "updated"
			if !p.existed {
				p.status = "installed"
			}
		}
	} else if p.changes() {
		p.status = "removed"
		if actions["SKILL.md"].Action == "keep" {
			p.status = "partially removed"
		}
	} else if p.existed {
		p.status = "foreign"
	}
}

func (p *skillPlan) reportPersonalEntries(entries map[string]installedSkillFile) {
	for name, file := range entries {
		if file.unreadable {
			p.files = append(p.files, skillFile{Path: name + "/", Action: "keep", Unreadable: true})
		} else if personalSkillLink(name, file.FileMode) {
			p.files = append(p.files, skillFile{Path: name, Action: "keep"})
		}
	}
	sort.Slice(p.files, func(i, j int) bool { return p.files[i].Path < p.files[j].Path })
}

type skillOwnership int

const (
	skillForeign skillOwnership = iota // also the zero value for a missing inventory entry
	skillOwned
	skillAdoptable
	skillEdited
	skillEmpty
)

type installedSkillFile struct {
	fs.FileMode
	unreadable  bool
	usable      bool // the entry point has ACR frontmatter and a nonempty body
	editedEntry bool // replacing this entry requires explicit approval
	kind        skillOwnership
	body, hash  string
}

func personalSkillLink(name string, mode fs.FileMode) bool {
	return mode&os.ModeSymlink != 0 && name != "references" && name != skillReceipt && !slices.Contains(skillNames, name)
}

// Classify from live bytes and receipt evidence before selecting a command's actions.
// Only bundled regular files need to be read. Personal links remain opaque.
func classifySkillFile(root *os.Root, name string, mode fs.FileMode, desired []string, hashes skillHashes, hasReceipt bool) (installedSkillFile, error) {
	file := installedSkillFile{FileMode: mode}
	i := slices.Index(skillNames, name)
	if i < 0 || !mode.IsRegular() {
		return file, nil
	}
	data, err := root.ReadFile(name)
	if err != nil {
		return file, err
	}
	file.body = string(data)
	file.hash = digest(file.body)
	file.usable = name == "SKILL.md" && isACRSkill(data)
	switch {
	case len(bytes.TrimSpace(data)) == 0:
		file.kind = skillEmpty
	case hashes[i] == file.hash:
		file.kind = skillOwned
	case !hasReceipt && matchesLegacyBundle(name, file.body, desired[i], file.hash):
		file.kind = skillAdoptable
	case hashes[i] != "-" || file.usable:
		file.kind = skillEdited
	}
	file.editedEntry = name == "SKILL.md" && (file.kind == skillEdited || file.kind == skillEmpty && hashes[i] != "-")
	return file, nil
}

func isACRSkill(data []byte) bool {
	fields, skillBody, _ := adapter.ParseFrontmatter(data, "SKILL.md")
	metadata, _ := fields["metadata"].(map[string]any)
	description, _ := fields["description"].(string)
	return metadata["generated-by"] == "acr" && fields["name"] == "acr" && strings.TrimSpace(description) != "" && len(bytes.TrimSpace(skillBody)) != 0
}

// Use native names because fs.FS paths must be valid UTF-8.
func skillChildren(root *os.Root, dir string) ([]fs.DirEntry, error) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	children, err := f.ReadDir(-1)
	if closeErr := f.Close(); closeErr != nil {
		return nil, errors.Join(err, closeErr)
	}
	return children, err
}

func readSkillEntries(root *os.Root, dir string, entries map[string]installedSkillFile) error {
	children, err := skillChildren(root, dir)
	if errors.Is(err, os.ErrPermission) && dir != "." && (dir != "references" || entries[skillReceipt].FileMode&os.ModeSymlink != 0) {
		entries[dir] = installedSkillFile{FileMode: os.ModeDir, unreadable: true}
		return nil
	}
	if err != nil {
		return err
	}
	var dirs []string
	for _, child := range children {
		name := filepath.Join(dir, child.Name())
		// Ask this directory whether a differently spelled bundled name resolves.
		// An exact sibling on a case-sensitive volume remains a separate entry.
		for _, bundled := range []string{"SKILL.md", "references", "references/cli.md", skillReceipt} {
			if dir != filepath.Dir(bundled) || name == bundled || !strings.EqualFold(name, bundled) || slices.ContainsFunc(children, func(d fs.DirEntry) bool { return d.Name() == filepath.Base(bundled) }) {
				continue
			}
			_, err := root.Lstat(bundled)
			if err == nil {
				name = bundled
				break
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		entries[name] = installedSkillFile{FileMode: child.Type()}
		if child.IsDir() {
			dirs = append(dirs, name)
		}
	}
	// Inventory personal directories for the keep report even on a blocked install.
	for _, name := range dirs {
		if err := readSkillEntries(root, name, entries); err != nil {
			return err
		}
	}
	return nil
}

func (p *skillPlan) apply(ctx context.Context, markdown, reference string) (err error) {
	if err = os.MkdirAll(p.base, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(p.base)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return err
	}
	unlock, err := p.lockSkills(ctx, root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	// Confirmation runs without the lock. Reject a stale plan before any writes.
	check := skillPlan{path: p.path, invocation: p.invocation, approvedHash: p.approvedHash}
	if err = check.planAt(root, markdown, reference); err != nil {
		return err
	}
	if check.status != p.status || !slices.Equal(check.files, p.files) || !maps.Equal(check.discard, p.discard) || check.hashes != p.hashes {
		return diagnostic.WithAdvice(errors.New("skill changed during the operation"), "retry")
	}
	if p.invocation.Subcommand == "remove" {
		return p.remove(root)
	}
	return p.install(root)
}

// Keep the entry point usable until its reference is ready. The old receipt
// stays authoritative until both files are in place.
var skillWriteOrder = []string{"references/cli.md", "SKILL.md", skillReceipt}

// The two matching names distinguish this writer's payload from personal
// directories and from older stages that could contain a previous install.
const skillStagePrefix = ".acr-skill-stage-v1-"

var skillStageName = regexp.MustCompile(`^\.acr-skill-stage-v1-([A-Z2-7]{26,})$`)

var legacySkillStageName = regexp.MustCompile(`^\.acr-(skill-schema_version=1-)?[A-Z2-7]{26,}$`)

func (p *skillPlan) cleanSkillStages(root *os.Root) error {
	if root == nil {
		return nil
	}
	parent := filepath.Dir(p.path)
	entries, err := skillChildren(root, parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		stage := filepath.Join(parent, entry.Name())
		match := skillStageName.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		children, err := skillChildren(root, stage)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			payload := "new-" + match[1]
			if len(children) != 1 || !children[0].IsDir() || children[0].Name() != payload {
				continue
			}
			if err := root.RemoveAll(filepath.Join(stage, payload)); err != nil {
				return skillCleanupError("delete staged skill", filepath.Join(root.Name(), stage), err)
			}
		}
		if err := root.Remove(stage); err != nil {
			return skillCleanupError("delete staged skill", filepath.Join(root.Name(), stage), err)
		}
	}
	return nil
}

func (p *skillPlan) install(root *os.Root) (err error) {
	nonce := rand.Text()
	stage := filepath.Join(filepath.Dir(p.path), skillStagePrefix+nonce)
	if err = root.Mkdir(stage, 0o700); err != nil {
		return err
	}
	defer func() {
		if e := root.RemoveAll(stage); e != nil {
			err = errors.Join(err, skillCleanupError("delete staged skill", filepath.Join(root.Name(), stage), e))
		}
	}()
	payload := filepath.Join(stage, "new-"+nonce)
	if err = root.MkdirAll(filepath.Join(payload, "references"), 0o755); err != nil {
		return err
	}
	hashes := p.hashes
	if !p.existed {
		hashes[2] = directoryHash(root, payload)
		hashes[3] = directoryHash(root, filepath.Join(payload, "references"))
	} else if slices.Contains(p.files, skillFile{Path: "references/", Action: "create"}) {
		dir := filepath.Join(p.path, "references")
		if err = root.Mkdir(dir, 0o755); err != nil {
			return err
		}
		hashes[3] = directoryHash(root, dir)
	}
	for _, name := range skillWriteOrder {
		data, write := p.writes[name]
		if !write {
			continue
		}
		if name == skillReceipt {
			data = hashes.encode()
		}
		if err = root.WriteFile(filepath.Join(payload, name), []byte(data), 0o644); err != nil {
			return err
		}
	}
	if !p.existed {
		return root.Rename(payload, p.path)
	}
	// Only new bytes enter the stage. Never move the installed tree or
	// unlink a file to make room for its replacement.
	for _, name := range skillWriteOrder {
		if _, write := p.writes[name]; !write {
			continue
		}
		from, to := filepath.Join(payload, name), filepath.Join(p.path, name)
		if hash, replace := p.discard[name]; replace {
			if err = verifySkillFile(root, to, hash); err != nil {
				return err
			}
			err = root.Rename(from, to)
		} else {
			// A concurrent arrival must not be overwritten.
			err = publishSkillFile(root, from, to)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Move the complete staged copy into an absent slot in one operation.
func publishSkillFile(root *os.Root, from, to string) error {
	src, err := root.Open(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := root.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := renameSkillExclusive(int(src.Fd()), filepath.Base(from), int(dst.Fd()), filepath.Base(to)); err != nil {
		cause := &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
		if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) {
			return diagnostic.WithAdvice(cause, "select a skill directory on a filesystem that supports exclusive rename")
		}
		return cause
	}
	return nil
}

func (p *skillPlan) remove(root *os.Root) error {
	for _, name := range skillWriteOrder {
		hash, remove := p.discard[name]
		if !remove {
			continue
		}
		target := filepath.Join(p.path, name)
		if err := verifySkillFile(root, target, hash); err != nil {
			return err
		}
		if err := root.Remove(target); err != nil {
			return diagnostic.WithAdvice(err, "check directory permissions and retry removal")
		}
	}
	// A late arrival makes the directory nonempty and prevents its removal.
	for i := len(skillDirectories) - 1; i >= 0; i-- {
		name := skillDirectories[i]
		if !slices.Contains(p.files, skillFile{Path: name + "/", Action: "remove", Owned: true}) {
			continue
		}
		dir := filepath.Join(p.path, name)
		if directoryHash(root, dir) != p.hashes[i+2] {
			return diagnostic.WithAdvice(fmt.Errorf("directory changed during removal at %s", filepath.Join(root.Name(), dir)), "retry removal")
		}
		if err := root.Remove(dir); err != nil {
			return diagnostic.WithAdvice(err, "check the retained directory and retry removal")
		}
	}
	return nil
}

func verifySkillFile(root *os.Root, name, hash string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		body, err := root.ReadFile(name)
		if err != nil {
			return err
		}
		if digest(string(body)) == hash {
			return nil
		}
	}
	return diagnostic.WithAdvice(fmt.Errorf("skill changed during the operation at %s", filepath.Join(root.Name(), name)), "inspect the file and retry")
}
