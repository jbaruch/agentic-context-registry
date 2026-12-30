//go:build darwin || linux

package eval

import (
	"context"
	"crypto/sha256"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Discovery sorts scenarios by ID. Length prefixes keep file boundaries distinct.
func scenarioHash(scenarios []scenario) string {
	h := sha256.New()
	for _, s := range scenarios {
		fmt.Fprintf(h, "%d:%s%d:%s%d:%s", len(s.ID), s.ID, len(s.task), s.task, len(s.rubric), s.rubric)
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

func saveResults(ctx context.Context, dir string, rev revision, contentHash, version string, date time.Time, r *runReport) (err error) {
	current, err := head(ctx, dir)
	if err != nil {
		return err
	}
	if current != rev.commit {
		return errors.New("checkout HEAD changed during eval; rerun on the intended release")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	root, err = openSuite(root, rev.suite)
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
	file, err := readResults(root)
	if err != nil {
		return err
	}
	hash := scenarioHash(rev.scenarios)
	var changes []string
	if file.ContentHash != contentHash {
		changes = append(changes, "package content")
	}
	if file.ScenarioHash != hash {
		changes = append(changes, "scenario definitions")
	}
	file.Agents = slices.DeleteFunc(file.Agents, func(old publishedAgent) bool { return old.ID == r.Agent })
	if len(changes) > 0 && len(file.Agents) > 0 {
		var dropped []string
		for _, old := range file.Agents {
			dropped = append(dropped, diagnostic.Escape(old.ID))
		}
		r.droppedResults = fmt.Sprintf("Dropped scores for %s because %s changed.", strings.Join(dropped, ", "), strings.Join(changes, " and "))
		file.Agents = nil
	}
	file.SchemaVersion, file.ContentHash, file.ScenarioHash = 1, contentHash, hash
	a := publishedAgent{ID: r.Agent, Model: r.Model, ACRVersion: version, RunDate: date.UTC().Format(time.RFC3339)}
	a.Total.Score, a.Total.BaselineScore = new(float64), new(float64)
	for _, s := range r.Scenarios {
		p := points{Score: new(float64), BaselineScore: new(float64)}
		for _, c := range s.Criteria {
			p.MaxScore += c.Weight
			if c.BaselineRate == nil {
				return errors.New("missing baseline rate; rerun eval to save results.json")
			}
			*p.Score += float64(c.Weight) * *c.WithPackageRate
			*p.BaselineScore += float64(c.Weight) * *c.BaselineRate
		}
		a.Scenarios = append(a.Scenarios, publishedScenario{s.ID, p})
		*a.Total.Score += *p.Score
		*a.Total.BaselineScore += *p.BaselineScore
		a.Total.MaxScore += p.MaxScore
	}
	file.Agents = append(file.Agents, a)
	for i, row := range file.Agents {
		_, _, public := native(row.ID)
		if row.Model != nil && !slices.Contains(public, *row.Model) {
			file.Agents[i].Model = nil
		}
	}
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if len(data)+1 > maxFileBytes {
		return errors.New("eval results exceed 256 KiB")
	}
	return realize.ReplaceFile(ctx, root, "results.json", append(data, '\n'), 0644)
}
