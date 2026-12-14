package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func reverify2Put(t *testing.T, root, relative, content string, mode os.FileMode) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func reverify2HashTree(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if relative == ".git" && entry.IsDir() {
			return filepath.SkipDir
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(filename)
			if err != nil {
				return err
			}
			result[relative] = "link:" + filepath.ToSlash(target)
			return nil
		}
		if entry.IsDir() {
			result[relative] = "dir"
			return nil
		}
		content, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(content)
		result[relative] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type reverify2Inventory struct {
	SchemaVersion int  `json:"schemaVersion"`
	DryRun        bool `json:"dryRun"`
	Wrote         bool `json:"wrote"`
	Agents        []struct {
		ID       string   `json:"id"`
		Covered  bool     `json:"covered"`
		Evidence []string `json:"evidence"`
	} `json:"agents"`
	Packages []struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		Manifest  string `json:"manifest"`
		Artifacts []struct {
			ID             string `json:"id"`
			Kind           string `json:"kind"`
			Classification string `json:"classification"`
		} `json:"artifacts"`
	} `json:"packages"`
	Preserved []struct {
		Path   string `json:"path"`
		Reason string `json:"reason"`
	} `json:"preserved"`
}
