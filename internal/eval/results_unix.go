//go:build darwin || linux

package eval

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type resultsFile struct {
	SchemaVersion int              `json:"schema_version"`
	Commit        string           `json:"commit"`
	Agents        []publishedAgent `json:"agents"`
}
type publishedAgent struct {
	ID         string              `json:"id"`
	Model      *string             `json:"model"`
	ACRVersion string              `json:"acr_version"`
	RunDate    string              `json:"run_date"`
	Skill      *string             `json:"skill,omitempty"`
	Scenarios  []publishedScenario `json:"scenarios"`
	Total      points              `json:"total"`
}
type points struct {
	Score    float64 `json:"score"`
	MaxScore int     `json:"max_score"`
}
type publishedScenario struct {
	ID string `json:"id"`
	points
}

func saveResults(ctx context.Context, dir, suite, commit, version string, date time.Time, r *runReport) (err error) {
	current, err := head(ctx, dir)
	if err != nil {
		return err
	}
	if current != commit {
		return errors.New("checkout HEAD changed during eval; rerun on the intended release")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	root, err = openSuite(root, suite)
	if err != nil {
		return err
	}
	defer root.Close()
	// Lock the directory inode. An atomic replacement changes the file inode.
	lock, err := root.Open(".")
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another results writer is active or directory locking failed: %w", err)
	}
	const name = "results.json"
	var file resultsFile
	old, err := readFile(root, name)
	switch {
	case err == nil:
		if err := json.Unmarshal(old, &file, json.RejectUnknownMembers(true)); err != nil || file.SchemaVersion != 1 {
			return errors.New("check results.json: expected eval results schema_version 1")
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if file.Commit != commit {
		file = resultsFile{SchemaVersion: 1, Commit: commit}
	}
	a := publishedAgent{ID: r.Agent, Model: publicModel(r.Model), ACRVersion: version, RunDate: date.UTC().Format(time.RFC3339)}
	for _, s := range r.Scenarios {
		p := points{}
		for _, c := range s.Criteria {
			p.MaxScore += c.Weight
			p.Score += float64(c.Weight) * *c.WithPackageRate
		}
		a.Scenarios = append(a.Scenarios, publishedScenario{s.ID, p})
		a.Total.Score += p.Score
		a.Total.MaxScore += p.MaxScore
	}
	file.Agents = slices.DeleteFunc(file.Agents, func(old publishedAgent) bool {
		return old.ID == a.ID || old.Skill != nil
	})
	for i := range file.Agents {
		file.Agents[i].Model = publicModel(file.Agents[i].Model)
	}
	file.Agents = append(file.Agents, a)
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if len(data)+1 > maxFileBytes {
		return errors.New("eval results exceed 256 KiB")
	}
	return realize.ReplaceFile(ctx, root, name, append(data, '\n'), 0644)
}

// Only canonical, public API IDs can enter an author-published result.
func publicModel(id *string) *string {
	if id != nil {
		switch *id {
		case "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5",
			"claude-opus-5-6", "claude-opus-5-5", "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-opus-4-5-20251101",
			"claude-sonnet-5-6", "claude-sonnet-5-5", "claude-sonnet-5", "claude-sonnet-4-6", "claude-sonnet-4-5-20250929",
			"claude-haiku-5-5", "claude-haiku-4-5-20251001":
			return id
		}
	}
	return nil
}
