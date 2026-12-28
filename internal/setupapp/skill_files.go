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
	"slices"
	"sort"
	"strings"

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
	recovery           string
	recoveryConflict   string
	editSummary        string
	editedHash         string
	approvedHash       string
	base, path, status string
	invocation         cli.Invocation
	files              []skillFile
	existed            bool
	complete           bool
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
	return p.conflictPath == "" && (len(p.writes) > 0 || len(p.discard) > 0)
}

func (p *skillPlan) removesTree() bool {
	return slices.Contains(p.files, skillFile{Path: "./", Action: "remove", Owned: true})
}

func (p *skillPlan) inspect(ctx context.Context, inv cli.Invocation, markdown, reference string) (err error) {
	p.invocation = inv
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
		return p.planAt(nil, p.path, markdown, reference)
	}
	defer root.Close()
	unlock, err := p.lockSkills(ctx, root)
	if errors.Is(err, os.ErrNotExist) {
		return p.planAt(nil, p.path, markdown, reference)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	previous, err := p.previousSkills(root)
	if err != nil {
		return err
	}
	if len(previous) != 0 {
		return p.recoverSkill(root, previous, markdown, reference)
	}
	return p.planAt(root, p.path, markdown, reference)
}

func (p *skillPlan) planAt(root *os.Root, path, markdown, reference string) error {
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
				if p.invocation.Subcommand != "status" {
					p.files = []skillFile{{Path: ".", Action: "keep"}}
				}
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
		if installed != nil {
			entry := entries["SKILL.md"]
			p.status = "foreign"
			if entry.usable {
				p.complete = strings.TrimSpace(entries["references/cli.md"].body) != ""
				p.status = "outdated"
				if entry.body == markdown && entries["references/cli.md"].body == reference {
					p.status = "current"
				}
			}
		}
		p.reportPersonalEntries(entries)
		return nil
	}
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
			if !owned {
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
		p.status = "foreign"
		return nil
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
	} else if p.existed {
		p.status = "foreign"
	}
	return nil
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
	if err = os.MkdirAll(p.base, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(p.base)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.MkdirAll(filepath.Dir(p.path), 0755); err != nil {
		return err
	}
	unlock, err := p.lockSkills(ctx, root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	// Another writer may have been interrupted since inspection or confirmation.
	previous, err := p.previousSkills(root)
	if err != nil {
		return err
	}
	if len(previous) != 0 {
		return diagnostic.WithAdvice(fmt.Errorf("interrupted skill operation at %s", filepath.Join(p.base, previous[0])), "retry to recover the previous skill")
	}
	return p.applyLocked(root, markdown, reference)
}

func (p *skillPlan) applyLocked(root *os.Root, markdown, reference string) (err error) {
	stage := filepath.Join(filepath.Dir(p.path), skillStagePrefix+rand.Text()[:skillTokenLength])
	if err = root.Mkdir(stage, 0700); err != nil {
		return err
	}
	// Preserve the workspace if recovery needs a person to reconcile it.
	cleanStage := true
	defer func() {
		if cleanStage {
			if e := root.RemoveAll(stage); e != nil {
				err = errors.Join(err, skillCleanupError("delete staged skill", filepath.Join(root.Name(), stage), e))
			}
		}
	}()
	if !p.existed {
		payload := filepath.Join(stage, "new")
		if err = root.MkdirAll(filepath.Join(payload, "references"), 0o755); err != nil {
			return err
		}
		hashes := p.hashes
		hashes[2] = directoryHash(root, payload)
		hashes[3] = directoryHash(root, filepath.Join(payload, "references"))
		for name, data := range p.writes {
			file := filepath.Join(payload, name)
			if name == skillReceipt {
				data = hashes.encode()
			}
			if err = root.WriteFile(file, []byte(data), 0o644); err != nil {
				return err
			}
		}
		return root.Rename(payload, p.path)
	}
	previous := filepath.Join(stage, "previous")
	if err = root.Rename(p.path, previous); err != nil {
		return err
	}
	cleanStage = false
	// The isolated tree can be checked again and changed before publication.
	// Roll back each moved file before restoring the directory on failure.
	var saved, added []string
	madeReferences := false
	savedReferences := false
	published := false
	defer func() {
		if published {
			return
		}
		var restoreErr error
		for _, name := range added {
			restoreErr = errors.Join(restoreErr, root.Remove(filepath.Join(previous, name)))
		}
		if savedReferences {
			restoreErr = errors.Join(restoreErr, root.Rename(filepath.Join(stage, "references"), filepath.Join(previous, "references")))
		}
		for _, name := range saved {
			restoreErr = errors.Join(restoreErr, root.Rename(filepath.Join(stage, filepath.Base(name)), filepath.Join(previous, name)))
		}
		if madeReferences {
			restoreErr = errors.Join(restoreErr, root.Remove(filepath.Join(previous, "references")))
		}
		restoreErr = errors.Join(restoreErr, root.Rename(previous, p.path))
		if restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore previous skill using %s: %w", filepath.Join(root.Name(), stage), restoreErr))
			return
		}
		cleanStage = true
	}()
	check := skillPlan{invocation: p.invocation, approvedHash: p.approvedHash}
	if err = check.planAt(root, previous, markdown, reference); err != nil {
		return err
	}
	if check.status != p.status || !slices.Equal(check.files, p.files) || !maps.Equal(check.discard, p.discard) || check.hashes != p.hashes {
		return diagnostic.WithAdvice(errors.New("skill changed during the operation"), "retry")
	}

	removeTree := p.removesTree()
	if !removeTree {
		for name, hash := range p.discard {
			moved := filepath.Join(stage, filepath.Base(name))
			if err = root.Rename(filepath.Join(previous, name), moved); err != nil {
				return err
			}
			saved = append(saved, name)
			if err = verifySkillFile(root, moved, hash); err != nil {
				return err
			}
		}
		hashes := p.hashes
		if slices.Contains(p.files, skillFile{Path: "references/", Action: "create"}) {
			target := filepath.Join(previous, "references")
			if err = root.Mkdir(target, 0755); err != nil {
				return err
			}
			madeReferences = true
			hashes[3] = directoryHash(root, target)
		}
		for name, data := range p.writes {
			target := filepath.Join(previous, name)
			if name == skillReceipt {
				data = hashes.encode()
			}
			f, err := root.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			added = append(added, name)
			_, writeErr := f.WriteString(data)
			if err = errors.Join(writeErr, f.Close()); err != nil {
				return err
			}
		}
		if slices.Contains(p.files, skillFile{Path: "references/", Action: "remove", Owned: true}) {
			retired := filepath.Join(stage, "references")
			if err = root.Rename(filepath.Join(previous, "references"), retired); err != nil {
				return err
			}
			savedReferences = true
			entries, err := fs.ReadDir(root.FS(), retired)
			if err != nil {
				return err
			}
			if len(entries) != 0 || directoryHash(root, retired) != p.hashes[3] {
				return diagnostic.WithAdvice(errors.New("references directory changed during removal"), "retry")
			}
		}
		if err = root.Rename(previous, p.path); err != nil {
			return err
		}
	} else {
		// Once deletion starts, a partial tree must never be restored as a skill.
		retired := filepath.Join(stage, "removed")
		if err = root.Rename(previous, retired); err != nil {
			return err
		}
		previous = retired
	}
	published = true
	for _, name := range saved {
		if err = verifySkillFile(root, filepath.Join(stage, filepath.Base(name)), p.discard[name]); err != nil {
			return err
		}
	}
	if removeTree {
		// Do not recursively delete the retired tree: a late arrival stays recoverable.
		for name, hash := range p.discard {
			target := filepath.Join(previous, name)
			if err = verifySkillFile(root, target, hash); err != nil {
				return err
			}
			if err = root.Remove(target); err != nil {
				return skillCleanupError("delete the removed skill", filepath.Join(root.Name(), previous), err)
			}
		}
	}
	for i := len(skillDirectories) - 1; i >= 0; i-- {
		name := skillDirectories[i]
		if !slices.Contains(p.files, skillFile{Path: name + "/", Action: "remove", Owned: true}) {
			continue
		}
		dir := filepath.Join(previous, name)
		if savedReferences {
			dir = filepath.Join(stage, name)
		}
		if directoryHash(root, dir) != p.hashes[i+2] {
			return fmt.Errorf("directory changed during removal at %s", filepath.Join(root.Name(), dir))
		}
		if err = root.Remove(dir); err != nil {
			return fmt.Errorf("inspect retained skill at %s: %w", filepath.Join(root.Name(), dir), err)
		}
	}
	cleanStage = true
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
	return fmt.Errorf("skill changed during the operation at %s", filepath.Join(root.Name(), name))
}
