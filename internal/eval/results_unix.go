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
	if file.ContentHash != contentHash {
		file = resultsFile{SchemaVersion: 1, ContentHash: contentHash}
	}
	a := publishedAgent{ID: r.Agent, Model: r.Model, ACRVersion: version, RunDate: date.UTC().Format(time.RFC3339)}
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
	file.Agents = slices.DeleteFunc(file.Agents, func(old publishedAgent) bool { return old.ID == a.ID })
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
