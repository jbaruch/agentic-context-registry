//go:build darwin || linux

package eval

import (
	"context"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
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
	Skill      *string             `json:"skill"`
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
	for part := range strings.SplitSeq(suite, "/") {
		info, err := root.Lstat(part)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("results require the committed suite directory without symlinks")
		}
		root, err = root.OpenRoot(part)
		if err != nil {
			return err
		}
		defer root.Close()
	}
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
	a := publishedAgent{ID: r.Agent, Model: r.Model, Skill: r.Skill, ACRVersion: version, RunDate: date.UTC().Format(time.RFC3339)}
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
		return old.ID == a.ID && (old.Skill == nil && a.Skill == nil || old.Skill != nil && a.Skill != nil && *old.Skill == *a.Skill)
	})
	file.Agents = append(file.Agents, a)
	data, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if len(data)+1 > maxFileBytes {
		return errors.New("eval results exceed 256 KiB")
	}
	tmp := ".results-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, root.Remove(tmp))
		}
	}()
	_, writeErr := f.Write(append(data, '\n'))
	if err := errors.Join(writeErr, f.Close(), ctx.Err()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}
