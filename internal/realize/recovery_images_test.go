package realize

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCommittedLockDecodeConflictRequiresJournalEvidence(t *testing.T) {
	const id = "tx-cleanup"
	const lockPath = ".agents/registry.lock"
	good := []byte("dependencies: []\n")
	malformed := []byte("dependencies: [\n")
	lock := journalEntry{Path: lockPath, AfterExists: true, AfterHash: contentHash(good)}
	for _, test := range []struct {
		name, directory string
		locks           []journalEntry
		wantConflict    bool
	}{
		{name: "no journal"},
		{name: "rollback v4", directory: id, locks: []journalEntry{lock}},
		{name: "missing lock record", directory: committedVendorPrefix + id},
		{name: "duplicate lock record", directory: committedVendorPrefix + id, locks: []journalEntry{lock, lock}},
		{name: "invalid hash", directory: committedVendorPrefix + id, locks: []journalEntry{{Path: lockPath, AfterExists: true, AfterHash: "invalid"}}},
		{name: "absent after-state", directory: committedVendorPrefix + id, locks: []journalEntry{{Path: lockPath, AfterHash: contentHash(good)}}},
		{name: "malformed bytes match recorded hash", directory: committedVendorPrefix + id, locks: []journalEntry{{Path: lockPath, AfterExists: true, AfterHash: contentHash(malformed)}}},
		{name: "unique recorded hash differs", directory: committedVendorPrefix + id, locks: []journalEntry{lock}, wantConflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := t.TempDir()
			if test.directory != "" {
				dir := filepath.Join(project, transactionDirectory, test.directory)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				entries := []journalEntry{{Path: ".agents/vendor/example/plugin", Operation: vendorCleanup, BeforeExists: true, BeforeHash: contentHash(nil)}}
				data, err := json.Marshal(journalManifest{ID: id, SchemaVersion: vendorCleanupJournalSchemaVersion, Entries: append(entries, test.locks...)})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, journalManifestFilename), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			_, pending, err := RootRecoveryBeforeImages(root)
			if err != nil {
				t.Fatal(err)
			}
			decodeErr := errors.New("fixture decode failure")
			err = pending.CommittedLockDecodeConflict(malformed, decodeErr)
			if !test.wantConflict {
				if err != nil {
					t.Fatalf("unexpected reclassification: %v", err)
				}
				return
			}
			var conflict *RecoveryConflictError
			if !errors.As(err, &conflict) || !conflict.Actionable() || !errors.Is(err, decodeErr) ||
				!strings.Contains(err.Error(), lock.AfterHash) {
				t.Fatalf("missing committed hash evidence or decode cause: %v", err)
			}
		})
	}
}

func TestRecoveryBeforeImagesIsReadOnlyAndChecked(t *testing.T) {
	for _, fixture := range []struct {
		name     string
		manifest string
		multiple bool
	}{
		{"readable and corrupt before-images", "", false},
		{"multiple journals", "", true},
		{"unsupported version", `{"schemaVersion":999,"id":"old","entries":[]}`, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project := t.TempDir()
			root, err := os.OpenRoot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if fixture.multiple || fixture.manifest != "" {
				writeFile(t, project, filepath.Join(transactionDirectory, "old", journalManifestFilename), fixture.manifest)
				if fixture.multiple {
					writeFile(t, project, filepath.Join(transactionDirectory, "other", journalManifestFilename), "")
				}
				before := treeSnapshot(t, project)
				_, _, err := RootRecoveryBeforeImages(root, "agents.yaml")
				var conflict *RecoveryConflictError
				var unsupported *UnsupportedJournalVersionError
				if errors.As(err, &conflict) != fixture.multiple || errors.As(err, &unsupported) != (fixture.manifest != "") ||
					errors.Unwrap(err) == nil || strings.Contains(err.Error(), project) {
					t.Fatalf("before-image inspection error = %v", err)
				}
				if !reflect.DeepEqual(before, treeSnapshot(t, project)) {
					t.Fatal("refused inspection changed the project")
				}
				return
			}
			if err := os.WriteFile(filepath.Join(project, "agents.yaml"), []byte("before\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			emptyBefore := treeSnapshot(t, project)
			if images, _, err := RootRecoveryBeforeImages(root, "agents.yaml"); err != nil || len(images) != 0 {
				t.Fatalf("no-journal result: %v %v", images, err)
			}
			if !reflect.DeepEqual(emptyBefore, treeSnapshot(t, project)) {
				t.Fatal("inspection created claim paths")
			}
			edits := []FileTransactionEdit{
				{Path: "agents.yaml", Operation: "splice", Before: []byte("before\n"), BeforeMode: 0o644, After: []byte("after\n"), AfterMode: 0o644},
				{Path: ".agents/registry.lock", Operation: "splice", BeforeAbsent: true, After: []byte("lock\n"), AfterMode: 0o644},
			}
			inspected := 0
			inspect := func() {
				before := treeSnapshot(t, project)
				images, _, err := RootRecoveryBeforeImages(root, "agents.yaml", ".agents/registry.lock")
				if err != nil || string(images["agents.yaml"]) != "before\n" {
					t.Fatalf("before-image: %v %v", images, err)
				}
				if value, exists := images[".agents/registry.lock"]; !exists || value != nil {
					t.Fatalf("absent before-image: %v", images)
				}
				if !reflect.DeepEqual(before, treeSnapshot(t, project)) {
					t.Fatal("inspection mutated journal/project")
				}
				inspected++
			}
			err = ApplyFileTransactionWithHooks(project, edits, nil, FileTransactionHooks{
				TransactionID: func() (string, error) { return "tx-preview", nil },
				BeforeEdit: func(index int, _ FileTransactionEdit) error {
					if index == 0 {
						inspect()
					}
					return nil
				},
				AfterEdit: func(index int, _ FileTransactionEdit) error {
					if index != 1 {
						return nil
					}
					inspect()
					image := filepath.Join(project, transactionDirectory, "tx-preview", "before", "000000")
					if err := os.WriteFile(image, []byte("corrupt"), 0o600); err != nil {
						return err
					}
					before := treeSnapshot(t, project)
					_, _, err := RootRecoveryBeforeImages(root, "agents.yaml")
					var conflict *RecoveryConflictError
					if !errors.As(err, &conflict) {
						t.Fatalf("corrupt image accepted: %v", err)
					}
					if !reflect.DeepEqual(before, treeSnapshot(t, project)) {
						t.Fatal("corrupt image inspection wrote files")
					}
					return os.WriteFile(image, []byte("before\n"), 0o600)
				},
			})
			if err != nil || inspected != 2 {
				t.Fatalf("transaction/control: %d %v", inspected, err)
			}
		})
	}
}
