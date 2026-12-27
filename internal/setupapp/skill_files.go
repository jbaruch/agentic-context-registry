package setupapp

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const skillReceipt = ".acr-skill-hashes"

var skillNames = []string{"SKILL.md", "references/cli.md"}

type skillFile struct {
	Path   string `json:"path"`
	Action string `json:"action"`
	Owned  bool   `json:"owned"`
}

type skillPlan struct {
	forceCanInstall    bool
	base, path, status string
	invocation         cli.Invocation
	files              []skillFile
	blocked            bool
	existed            bool
	// Keep the original directory (and its permissions) around personal entries.
	keepDirectory bool
	// discard holds only known regular files with their verified hashes.
	discard map[string]string
	writes  map[string]string
}

func digest(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func receipt(hashes []string) string {
	body := "ACR skill hashes schema_version=1\n" + strings.Join(hashes, "\n") + "\n"
	return body + digest(body) + "\n"
}

func readReceipt(root *os.Root) ([]string, string, error) {
	empty := []string{"-", "-"}
	info, err := root.Lstat(skillReceipt)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return empty, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	// A receipt has two hashes and a checksum. Avoid reading arbitrary user data.
	if info.Size() > 256 {
		return empty, "", nil
	}
	data, err := root.ReadFile(skillReceipt)
	if err != nil {
		return nil, "", err
	}
	fields := strings.Split(string(data), "\n")
	if len(fields) != 5 {
		return empty, "", nil
	}
	hashes := fields[1:3]
	for _, hash := range hashes {
		if hash != "-" {
			b, err := hex.DecodeString(hash)
			if err != nil || len(b) != sha256.Size || strings.ToLower(hash) != hash {
				return empty, "", nil
			}
		}
	}
	if string(data) != receipt(hashes) {
		return empty, "", nil
	}
	return hashes, string(data), nil
}

func (p *skillPlan) changes() bool { return !p.blocked && (len(p.writes) > 0 || len(p.discard) > 0) }

func (p *skillPlan) inspect(inv cli.Invocation, markdown, reference string) error {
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
	if root != nil {
		defer root.Close()
	}
	return p.planAt(root, p.path, markdown, reference)
}

func (p *skillPlan) planAt(root *os.Root, path, markdown, reference string) error {
	p.status = "missing"
	setup := p.invocation.Subcommand == "setup"
	desired := []string{markdown, reference}
	entries := map[string]os.FileMode{}
	contents := map[string]string{}
	var installed *os.Root
	if root != nil {
		parent := filepath.Dir(path)
		info, err := root.Lstat(parent)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return skillSymlink(filepath.Join(root.Name(), parent))
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		info, err = root.Lstat(path)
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
					p.files = []skillFile{{".", "keep", false}}
				}
				p.blocked = setup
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
			for _, name := range skillNames {
				if mode, ok := entries[name]; ok && mode.IsRegular() {
					body, err := installed.ReadFile(name)
					if err != nil {
						return err
					}
					contents[name] = string(body)
				}
			}
			p.status = skillStatus(contents, markdown, reference)
		}
	}
	if p.invocation.Subcommand == "status" {
		return nil
	}
	status := p.status
	hashes := []string{"-", "-"}
	var record string
	if installed != nil {
		var err error
		hashes, record, err = readReceipt(installed)
		if err != nil {
			return err
		}
	}
	p.writes = map[string]string{}
	p.discard = map[string]string{}
	actions := map[string]skillFile{}

	for i, name := range skillNames {
		if name == "references/cli.md" {
			if mode, ok := entries["references"]; ok && !mode.IsDir() {
				p.blocked = setup
				continue
			}
		}
		mode, exists := entries[name]
		if !exists {
			if setup {
				p.writes[name] = desired[i]
				hashes[i] = digest(desired[i])
				actions[name] = skillFile{name, "write", false}
			}
			continue
		}
		body := contents[name]
		regular := mode.IsRegular()
		owned := regular && digest(body) == hashes[i]
		switch {
		case setup && regular && body == desired[i]:
			if !owned {
				actions[name] = skillFile{name, "keep", false}
			}
		case !owned:
			actions[name] = skillFile{name, "keep", false}
			// An outdated legacy file cannot be refreshed without ownership evidence.
			if setup && record == "" && status == "outdated" {
				p.blocked = true
			}
			if setup && (!regular || strings.TrimSpace(body) == "" || name == "SKILL.md" && status == "foreign") {
				p.blocked = true
			}
		case setup:
			p.writes[name] = desired[i]
			p.discard[name] = hashes[i]
			hashes[i] = digest(desired[i])
			actions[name] = skillFile{name, "replace", true}
		default:
			p.discard[name] = hashes[i]
			actions[name] = skillFile{name, "remove", true}
		}
	}
	if setup && len(p.writes) > 0 {
		data := receipt(hashes)
		if record != data {
			if _, occupied := entries[skillReceipt]; occupied && record == "" {
				p.blocked = true
				actions[skillReceipt] = skillFile{skillReceipt, "keep", false}
			}
			p.writes[skillReceipt] = data
			action := "write"
			if record != "" {
				action = "replace"
				p.discard[skillReceipt] = digest(record)
			}
			if actions[skillReceipt].Action != "keep" {
				actions[skillReceipt] = skillFile{skillReceipt, action, record != ""}
			}
		}
	} else if !setup && record != "" {
		p.discard[skillReceipt] = digest(record)
		actions[skillReceipt] = skillFile{skillReceipt, "remove", true}
	}
	for name, mode := range entries {
		if p.discard[name] != "" {
			continue
		}
		if _, known := actions[name]; !mode.IsDir() && !known && !slices.Contains(skillNames, name) && !(name == skillReceipt && record != "") {
			actions[name] = skillFile{name, "keep", false}
		}
		if mode.IsDir() && name != "references" || actions[name].Action == "keep" {
			p.keepDirectory = true
		}
	}
	if setup && status == "foreign" && !p.invocation.SkillForce && !p.blocked {
		p.forceCanInstall = true
		p.blocked = true
	}
	for _, file := range actions {
		if p.blocked && file.Action != "keep" {
			continue
		}
		p.files = append(p.files, file)
	}
	sort.Slice(p.files, func(i, j int) bool { return p.files[i].Path < p.files[j].Path })
	if p.blocked {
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

func skillStatus(contents map[string]string, markdown, reference string) string {
	body := contents["SKILL.md"]
	fields, skillBody, _ := adapter.ParseFrontmatter([]byte(body), "SKILL.md")
	metadata, _ := fields["metadata"].(map[string]any)
	description, _ := fields["description"].(string)
	if metadata["generated-by"] != "acr" || fields["name"] != "acr" || strings.TrimSpace(description) == "" || len(bytes.TrimSpace(skillBody)) == 0 {
		return "foreign"
	}
	if body != markdown || contents["references/cli.md"] != reference {
		return "outdated"
	}
	return "current"
}

// Use native names because fs.FS paths must be valid UTF-8.
func readSkillEntries(root *os.Root, dir string, entries map[string]os.FileMode) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	children, err := f.ReadDir(-1)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	for _, child := range children {
		name := filepath.Join(dir, child.Name())
		if child.Type()&os.ModeSymlink != 0 {
			return skillSymlink(filepath.Join(root.Name(), name))
		}
		entries[name] = child.Type()
		if child.IsDir() {
			if err := readSkillEntries(root, name, entries); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *skillPlan) apply(markdown, reference string) (err error) {
	if err = os.MkdirAll(p.base, 0755); err != nil {
		return err
	}
	root, err := os.OpenRoot(p.base)
	if err != nil {
		return err
	}
	defer root.Close()
	parent := filepath.Dir(p.path)
	if err = root.MkdirAll(parent, 0755); err != nil {
		return err
	}
	stage := filepath.Join(parent, ".acr-"+rand.Text())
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
		for name, data := range p.writes {
			file := filepath.Join(payload, name)
			if err = root.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				return err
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
	published := false
	defer func() {
		if published {
			return
		}
		var restoreErr error
		for _, name := range added {
			restoreErr = errors.Join(restoreErr, root.Remove(filepath.Join(previous, name)))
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
	check := skillPlan{invocation: p.invocation}
	if err = check.planAt(root, previous, markdown, reference); err != nil {
		return err
	}
	if check.status != p.status || !slices.Equal(check.files, p.files) || !maps.Equal(check.discard, p.discard) || check.keepDirectory != p.keepDirectory {
		return diagnostic.WithAdvice(errors.New("skill changed during the operation"), "retry")
	}

	removeTree := p.invocation.Subcommand == "remove" && !p.keepDirectory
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
		for name, data := range p.writes {
			target := filepath.Join(previous, name)
			if filepath.Dir(name) != "." {
				if err = root.Mkdir(filepath.Dir(target), 0755); err == nil {
					madeReferences = true
				} else if !errors.Is(err, os.ErrExist) {
					return err
				}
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
		if err = root.Rename(previous, p.path); err != nil {
			return err
		}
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
		for _, dir := range []string{filepath.Join(previous, "references"), previous} {
			if err = root.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("inspect retained skill at %s: %w", filepath.Join(root.Name(), previous), err)
			}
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
