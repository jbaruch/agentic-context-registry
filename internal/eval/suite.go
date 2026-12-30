package eval

import (
	"bytes"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

type resultsFile struct {
	SchemaVersion int              `json:"schema_version"`
	ContentHash   string           `json:"content_hash"`
	ScenarioHash  string           `json:"scenario_hash"`
	Agents        []publishedAgent `json:"agents"`
}
type publishedAgent struct {
	ID         string              `json:"id"`
	Model      *string             `json:"model"`
	ACRVersion string              `json:"acr_version"`
	RunDate    string              `json:"run_date"`
	Scenarios  []publishedScenario `json:"scenarios"`
	Total      points              `json:"total"`
}
type points struct {
	Score         *float64 `json:"score"`
	BaselineScore *float64 `json:"baseline_score"`
	MaxScore      int      `json:"max_score"`
}
type publishedScenario struct {
	ID string `json:"id"`
	points
}

func readResults(root *os.Root) (file resultsFile, err error) {
	data, err := readFile(root, "results.json")
	switch {
	case errors.Is(err, os.ErrNotExist):
		return file, nil
	case err == nil && (json.Unmarshal(data, &file, json.RejectUnknownMembers(true)) != nil || file.SchemaVersion != 1):
		return file, errors.New("check results.json: expected eval results schema_version 1")
	}
	for i, agent := range file.Agents {
		if agent.Total.Score == nil || agent.Total.BaselineScore == nil {
			return file, fmt.Errorf("check results.json: include score and baseline_score in agents[%d].total", i)
		}
		for j, scenario := range agent.Scenarios {
			if scenario.Score == nil || scenario.BaselineScore == nil {
				return file, fmt.Errorf("check results.json: include score and baseline_score in agents[%d].scenarios[%d]", i, j)
			}
		}
	}
	return file, err
}

const maxFileBytes = 256 << 10

// maxTotalScore keeps a scenario's summed weights far from integer overflow.
const maxTotalScore = 1_000_000

type scenario struct {
	task     []byte
	rubric   []byte
	ID       string      `json:"id"`
	Skill    *string     `json:"skill"`
	Criteria []criterion `json:"criteria"`
}

type criterion struct {
	ID     string `json:"id"`
	Weight int    `json:"weight"`
}

// Open each component separately so a suite cannot lead through a symlink.
func openSuite(root *os.Root, dir string) (*os.Root, error) {
	return openComponent(root, dir, dir)
}

type missingSuite struct{ path string }

func (e *missingSuite) Error() string {
	return fmt.Sprintf("Add a scenario directory under %s with task.md and criteria.json", e.path)
}

func openComponent(root *os.Root, dir, full string) (*os.Root, error) {
	component, rest, more := strings.Cut(dir, "/")
	info, err := root.Lstat(component)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &missingSuite{full}
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q must be a directory without symlinks", dir)
	}
	child, err := root.OpenRoot(component)
	if err != nil || !more {
		return child, err
	}
	defer child.Close()
	return openComponent(child, rest, full)
}

func discover(root *os.Root, pkg manifest.Manifest, skill string) ([]scenario, error) {
	dir, err := pkg.EvalsPath()
	if err != nil {
		return nil, err
	}
	root, err = openSuite(root, dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	var scenarios []scenario
	for _, entry := range entries {
		name := entry.Name()
		switch name {
		case "README.md", "results.json":
			if !entry.Type().IsRegular() {
				return nil, fmt.Errorf("%q must be a regular file without symlinks", name)
			}
			if name == "results.json" && skill == "" {
				if _, err := readResults(root); err != nil {
					return nil, err
				}
			}
		case "skills":
			if !entry.IsDir() {
				return nil, errors.New("skills is reserved for skill directories")
			}
			skills, err := fs.ReadDir(root.FS(), name)
			if err != nil {
				return nil, err
			}
			for _, folder := range skills {
				id := folder.Name()
				if !folder.IsDir() || !slices.ContainsFunc(pkg.Artifacts.Skills, func(s manifest.SkillArtifact) bool { return s.ID == id }) {
					return nil, fmt.Errorf("skills/%q must be a directory named for a declared skill", id)
				}
				cases, err := fs.ReadDir(root.FS(), path.Join(name, id))
				if err != nil {
					return nil, err
				}
				for _, item := range cases {
					s, err := loadScenario(root, path.Join(name, id, item.Name()), &id)
					if err != nil {
						return nil, err
					}
					scenarios = append(scenarios, s)
				}
			}
		default:
			s, err := loadScenario(root, name, nil)
			if err != nil {
				return nil, err
			}
			scenarios = append(scenarios, s)
		}
	}
	if len(scenarios) == 0 {
		return nil, &missingSuite{dir}
	}
	slices.SortFunc(scenarios, func(a, b scenario) int { return strings.Compare(a.ID, b.ID) })
	return scenarios, nil
}

func loadScenario(root *os.Root, id string, skill *string) (scenario, error) {
	if !utf8.ValidString(id) {
		return scenario{}, errors.New("use UTF-8 scenario names")
	}
	info, err := root.Lstat(id)
	if err != nil {
		return scenario{}, err
	}
	if !info.IsDir() {
		return scenario{}, fmt.Errorf("%q must be a scenario directory without symlinks", id)
	}
	entries, err := fs.ReadDir(root.FS(), id)
	if err != nil {
		return scenario{}, err
	}
	if len(entries) != 2 || entries[0].Name() != "criteria.json" || entries[1].Name() != "task.md" {
		return scenario{}, fmt.Errorf("%q must contain exactly criteria.json and task.md", id)
	}
	task, err := readFile(root, path.Join(id, "task.md"))
	if err != nil {
		return scenario{}, err
	}
	if len(bytes.TrimSpace(task)) == 0 {
		return scenario{}, fmt.Errorf("%s: describe the task", path.Join(id, "task.md"))
	}
	filename := path.Join(id, "criteria.json")
	data, err := readFile(root, filename)
	if err != nil {
		return scenario{}, err
	}
	criteria, err := decodeCriteria(data)
	if err != nil {
		return scenario{}, fmt.Errorf("%s: %w", filename, err)
	}
	return scenario{task: task, rubric: data, ID: id, Skill: skill, Criteria: criteria}, nil
}

func readFile(root *os.Root, name string) ([]byte, error) {
	data, _, err := readRegular(root, name, maxFileBytes)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%q must be UTF-8 and at most 256 KiB", name)
	}
	return data, nil
}

func readRegular(root *os.Root, name string, limit int64) ([]byte, os.FileMode, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%q must be a regular file without symlinks", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(data)) > limit {
		return nil, 0, fmt.Errorf("%q exceeds %d bytes", name, limit)
	}
	return data, info.Mode(), nil
}

func decodeCriteria(data []byte) ([]criterion, error) {
	var rubric struct {
		Context   *string `json:"context"`
		Type      string  `json:"type"`
		Checklist []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			MaxScore    int    `json:"max_score"`
		} `json:"checklist"`
	}
	// JSON v2 also rejects duplicate keys, case variants and trailing input.
	if err := json.Unmarshal(data, &rubric, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("expected one strict weighted checklist: %w", err)
	}
	if rubric.Context == nil || rubric.Type != "weighted_checklist" || len(rubric.Checklist) < 1 || len(rubric.Checklist) > 10 {
		return nil, errors.New("provide a context string, type weighted_checklist and 1 to 10 checklist items")
	}
	seen := map[string]bool{}
	total := 0
	var criteria []criterion
	for i, row := range rubric.Checklist {
		if strings.TrimSpace(row.Name) == "" || seen[row.Name] || strings.TrimSpace(row.Description) == "" || row.MaxScore <= 0 {
			return nil, fmt.Errorf("checklist[%d] needs a unique name, a description and a positive integer max_score", i)
		}
		if row.MaxScore > maxTotalScore-total {
			return nil, fmt.Errorf("checklist max_score values must total at most %d", maxTotalScore)
		}
		total += row.MaxScore
		seen[row.Name] = true
		criteria = append(criteria, criterion{ID: row.Name, Weight: row.MaxScore})
	}
	return criteria, nil
}
