package setup

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestInstructionSourceRollback(t *testing.T) {
	const name = realize.ProjectInstructionsPath
	for _, change := range []string{"unchanged", "content", "mode"} {
		t.Run(change, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			migration := instructionMigration{prose: []byte("original")}
			rollback, err := migration.create(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := migration.create(root); !errors.Is(err, os.ErrExist) {
				t.Fatalf("exclusive create collision: %v", err)
			}
			want := "original"
			switch change {
			case "content":
				want = "modified"
				err = root.WriteFile(name, []byte(want), 0o644)
			case "mode":
				err = root.Chmod(name, 0o444)
			}
			if err != nil {
				t.Fatal(err)
			}
			err = rollback()
			if change == "unchanged" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("source after rollback: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("expected retained source in rollback error, got %v", err)
			}
			if content, err := root.ReadFile(name); err != nil || string(content) != want {
				t.Fatalf("source after rollback = %q, %v", content, err)
			}
		})
	}
}
