package realize

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestJournalCreatedDirectoryIdentityRoundTrip(t *testing.T) {
	const id = "directory-identity"
	directory := journalDirectory{Path: ".codex/skills/nested", Device: 0, Inode: 34}
	encoded, err := marshalJournal(journalManifest{
		SchemaVersion: journalSchemaVersion, ID: id, Entries: []journalEntry{},
		Directories: []journalDirectory{directory},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := decodeJournal(id, id, encoded, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Directories) != 1 || manifest.Directories[0] != directory {
		t.Fatalf("round-tripped directory = %+v, want %+v", manifest.Directories, directory)
	}
}

func TestJournalRejectsInvalidCreatedDirectoryIdentity(t *testing.T) {
	const id = "directory-identity"
	const noIdentity = "has no filesystem identity"
	for _, fixture := range []struct{ name, fields, want string }{
		{"missing device", `"inode":34`, noIdentity},
		{"null device", `"device":null,"inode":34`, noIdentity},
		{"missing inode", `"device":0`, noIdentity},
		{"null inode", `"device":0,"inode":null`, noIdentity},
		{"zero inode", `"device":12,"inode":0`, noIdentity},
		{"unknown field", `"device":0,"inode":34,"extra":false`, `unknown field "extra"`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			encoded := `{"schemaVersion":1,"id":"` + id + `","entries":[],"directories":[{"path":".codex/skills/nested",` + fixture.fields + `}]}`
			_, err := decodeJournal(id, id, []byte(encoded), nil)
			var conflict *RecoveryConflictError
			if !errors.As(err, &conflict) || !strings.Contains(conflict.Detail, fixture.want) {
				t.Fatalf("decodeJournal error = %v, want recovery conflict containing %q", err, fixture.want)
			}
		})
	}
}

func TestVersionTwoJournalStillRecovers(t *testing.T) {
	project := t.TempDir()
	const vendor = ".agents/vendor/zeta/alpha"
	writeFile(t, project, vendor+"/rules/rule.md", "vendor rule\n")
	writeFile(t, project, "agents.yaml", "agents: [cursor]\n")
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	hash, err := fingerprintVendorTree(root, vendor, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := []byte("agents: [codex]\n")
	writeJournalFixture(t, project, journalManifest{SchemaVersion: 2, ID: "released-vendor", Entries: []journalEntry{
		{Path: vendor, Operation: "vendor-promote", AfterExists: true, AfterHash: hash},
		{Path: "agents.yaml", BeforeExists: true, BeforeHash: contentHash(before), BeforeSize: int64(len(before)), BeforeMode: 0o644,
			BeforeImage: "before/000000", AfterExists: true, AfterHash: contentHash([]byte("agents: [cursor]\n")), AfterMode: 0o644},
	}}, before)
	// The live tree may already have moved when syncing its old parent fails.
	syncDir := rootedJournalDirectorySync
	t.Cleanup(func() { rootedJournalDirectorySync = syncDir })
	rootedJournalDirectorySync = func(dir *os.File) error {
		if filepath.Clean(dir.Name()) == filepath.Join(project, filepath.Dir(vendor)) {
			return syscall.EIO
		}
		return syncDir(dir)
	}
	for attempt := range 2 {
		rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project)
		if rolledBack || !errors.Is(err, syscall.EIO) {
			t.Fatalf("attempt %d with vendor parent EIO: rolledBack=%t, err=%v", attempt+1, rolledBack, err)
		}
		if got := readFile(t, project, recoveredVendorPath("released-vendor", 0)+"/rules/rule.md"); got != "vendor rule\n" {
			t.Fatalf("attempt %d lost promoted tree: %q", attempt+1, got)
		}
		if got := readFile(t, project, filepath.Join(transactionDirectory, "released-vendor", "before/000000")); got != string(before) {
			t.Fatalf("attempt %d lost journal before-image: %q", attempt+1, got)
		}
	}
	rootedJournalDirectorySync = syncDir
	if err := RecoverTransactions(t.Context(), project); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, project, "agents.yaml"); got != string(before) {
		t.Fatalf("v2 recovery restored agents.yaml to %q", got)
	}
	if _, err := root.Stat(vendor); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("v2 recovery left a live promoted vendor tree: %v", err)
	}
	if got := readFile(t, project, recoveredVendorPath("released-vendor", 0)+"/rules/rule.md"); got != "vendor rule\n" {
		t.Fatal("v2 recovery did not conserve the rolled-back vendor bytes")
	}
}

func TestJournalVersionRejectsMetadataFromAnotherFormat(t *testing.T) {
	cleanup := `[{"path":".agents/vendor/zeta/alpha","operation":"vendor-cleanup","beforeExists":true,"beforeHash":"sha256:` + strings.Repeat("a", 64) + `"}]`
	retained := `{"hash":"sha256:` + strings.Repeat("b", 64) + `","mode":420}`
	windowsRemoval := `[{"path":"notes.txt","operation":"remove","beforeExists":true,"beforeHash":"` + contentHash([]byte("original\n")) + `","beforeSize":9,"beforeMode":438,"beforeImage":"before/000000","removedImage":"removed/000000","originalRemoval":{"device":12,"inode":34,"security":"O:SYG:SYD:"},"afterExists":false}]`
	for _, fixture := range []struct {
		name, manifest, want string
		unsupported          bool
	}{
		{"v1 exclusion draft", `{"schemaVersion":1,"id":"fixture","entries":[{"path":".git/info/exclude","exclusionEdit":{"beforeGeneration":{}}}]}`, "requires schemaVersion 3", false},
		{"v2 null exclusion key", `{"schemaVersion":2,"id":"fixture","entries":[{"path":".git/info/exclude","exclusionEdit":null}]}`, "requires schemaVersion 3", false},
		{"v2 shadowed entries", `{"schemaVersion":2,"id":"fixture","entries":[{"path":".git/info/exclude","exclusionEdit":{}}],"entries":[]}`, "requires schemaVersion 3", false},
		{"v2 cleanup", `{"schemaVersion":2,"id":"fixture","entries":[{"path":".agents/vendor/zeta/alpha","operation":"vendor-cleanup"}]}`, "requires schemaVersion 4", false},
		{"v3 missing exclusion", `{"schemaVersion":3,"id":"fixture","entries":[]}`, "requires Git exclusion metadata", false},
		{"v3 unknown field", `{"schemaVersion":3,"id":"fixture","entries":[],"extra":false}`, "unknown field", false},
		{"v3 invalid exclusion operation", `{"schemaVersion":3,"id":"fixture","entries":[{"path":".git/info/exclude","gitExclusion":true,"physicalRoot":"/repository/.git/info","physicalPath":"exclude","operation":"remove","exclusionEdit":{}}]}`, "supported operation", false},
		{"v3 trailing JSON", `{"schemaVersion":3,"id":"fixture","entries":[]} {}`, "decode journal", false},
		{"v3 cleanup", `{"schemaVersion":3,"id":"fixture","entries":[{"path":".agents/vendor/zeta/alpha","operation":"vendor-cleanup"}]}`, "requires schemaVersion 4", false},
		{"v4 missing cleanup", `{"schemaVersion":4,"id":"fixture","entries":[]}`, "requires vendor cleanup metadata", false},
		{"v4 with rollback proof", `{"schemaVersion":4,"id":"fixture","entries":` + cleanup + `,"appliedRollback":{}}`, "appliedRollback requires schemaVersion 5 or 7", false},
		{"v4 with null rollback proof", `{"schemaVersion":4,"id":"fixture","entries":` + cleanup + `,"appliedRollback":null}`, "appliedRollback requires schemaVersion 5 or 7", false},
		{"v5 missing rollback proof", `{"schemaVersion":5,"id":"fixture","entries":` + cleanup + `}`, "invalid last-applied rollback evidence", false},
		{"v4 with retained lock", `{"schemaVersion":4,"id":"fixture","entries":` + cleanup + `,"retainedLock":null}`, "retainedLock requires schemaVersion 7", false},
		{"v5 with retained lock", `{"schemaVersion":5,"id":"fixture","entries":` + cleanup + `,"retainedLock":null}`, "retainedLock requires schemaVersion 7", false},
		{"v6 draft retained lock", `{"schemaVersion":6,"id":"fixture","entries":` + cleanup + `,"retainedLock":` + retained + `}`, "retainedLock requires schemaVersion 7 or 8", false},
		{"v7 Windows removal", `{"schemaVersion":7,"id":"fixture","entries":` + windowsRemoval + `}`, "originalRemoval requires schemaVersion 6", false},
		{"v7 missing retained lock", `{"schemaVersion":7,"id":"fixture","entries":` + cleanup + `}`, "invalid retained registry lock evidence", false},
		{"v7 without declaration change", `{"schemaVersion":7,"id":"fixture","entries":` + cleanup + `,"retainedLock":` + retained + `}`, "requires a journaled agents.yaml change", false},
		{"old then future", `{"schemaVersion":1,"schemaVersion":4,"id":"fixture","entries":[]}`, "exactly one", false},
		{"future then old", `{"schemaVersion":4,"schemaVersion":1,"id":"fixture","entries":[]}`, "exactly one", false},
		{"equal versions", `{"schemaVersion":3,"schemaVersion":3,"id":"fixture","entries":[]}`, "exactly one", false},
		{"uppercase alias", `{"SCHEMAVERSION":3,"id":"fixture","entries":[]}`, "case-exact", false},
		{"alias after exact", `{"schemaVersion":4,"SchemaVersion":3,"id":"fixture","entries":[]}`, "case-exact", false},
		{"alias before exact", `{"schemaversion":1,"schemaVersion":4,"id":"fixture","entries":[]}`, "case-exact", false},
		{"no version", `{"id":"fixture","entries":[{"schemaVersion":4}]}`, "missing schemaVersion", false},
		{"null version", `{"schemaVersion":null,"id":"fixture","entries":[]}`, "must be an integer", false},
		{"string version", `{"schemaVersion":"3","id":"fixture","entries":[]}`, "must be an integer", false},
		{"fractional version", `{"schemaVersion":3.0,"id":"fixture","entries":[]}`, "must be an integer", false},
		{"exponent version", `{"schemaVersion":3e0,"id":"fixture","entries":[]}`, "must be an integer", false},
		{"object version", `{"schemaVersion":{},"id":"fixture","entries":[]}`, "must be an integer", false},
		{"overflow version", `{"schemaVersion":123456789012345678901,"id":"fixture","entries":[]}`, "must be an integer", false},
		{"future shape", `{"schemaVersion":9,"id":"fixture","entries":{"new":"shape"},"newField":true}`, "run the matching ACR version", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project := t.TempDir()
			journal := filepath.Join(transactionDirectory, "fixture", journalManifestFilename)
			staging := filepath.Join(transactionDirectory, ".staging-future", "evidence")
			writeFile(t, project, journal, fixture.manifest)
			writeFile(t, project, staging, "uninterpreted staging\n")
			writeFile(t, project, "agents.yaml", "agents: [cursor]\n")
			err := RecoverTransactions(t.Context(), project)
			var version *UnsupportedJournalVersionError
			var conflict *RecoveryConflictError
			if err == nil || !strings.Contains(err.Error(), fixture.want) ||
				errors.As(err, &version) != fixture.unsupported || errors.As(err, &conflict) == fixture.unsupported {
				t.Fatalf("error = %v, want %q", err, fixture.want)
			}
			if got := readFile(t, project, journal); !bytes.Equal([]byte(got), []byte(fixture.manifest)) {
				t.Fatal("rejected journal was modified")
			}
			if got := readFile(t, project, "agents.yaml"); got != "agents: [cursor]\n" {
				t.Fatalf("rejected journal mutated project state: %q", got)
			}
			if got := readFile(t, project, staging); got != "uninterpreted staging\n" {
				t.Fatal("rejected journal altered staging")
			}
		})
	}
}

func TestJournalVersionOriginalRemoval(t *testing.T) {
	removal := fmt.Sprintf(`{"path":"notes.txt","operation":"remove","beforeExists":true,"beforeHash":%q,`+
		`"beforeMode":438,"beforeImage":"before/000000","removedImage":"removed/000000"}`, contentHash([]byte("original\n")))
	const identity = `{"device":12,"inode":34,"security":"O:SYG:SYD:"}`
	withIdentity := strings.TrimSuffix(removal, "}") + `,"originalRemoval":` + identity + "}"
	manifest := func(version int, entries string) string {
		return fmt.Sprintf(`{"schemaVersion":%d,"id":"fixture","entries":[%s]}`, version, entries)
	}
	exclusion := fmt.Sprintf(`{"path":".git/info/exclude","gitExclusion":true,"physicalRoot":%q,`+
		`"physicalPath":"exclude","operation":"splice","afterExists":true,"afterHash":%q,"exclusionEdit":{}}`,
		filepath.Join(t.TempDir(), ".git", "info"), contentHash([]byte("exclude\n")))
	for _, tc := range []struct{ name, data, want string }{
		{"v1 removal without identity", manifest(1, removal), ""},
		{"v1 with identity", manifest(1, withIdentity), "originalRemoval requires schemaVersion 6"},
		{"v2 with null alias", manifest(2, `{"OriginalRemoval":null}`), "originalRemoval requires schemaVersion 6"},
		{"v3 with shadowed identity", `{"schemaVersion":3,"id":"fixture","entries":[` + withIdentity + `],"entries":[]}`, "originalRemoval requires schemaVersion 6"},
		{"v4 with identity", manifest(4, withIdentity), "originalRemoval requires schemaVersion 6"},
		{"v6 with identity", manifest(6, withIdentity), ""},
		{"v6 with zero device", manifest(6, strings.Replace(withIdentity, `"device":12`, `"device":0`, 1)), ""},
		{"v6 mixed with exclusion", manifest(6, withIdentity+","+exclusion), ""},
		{"v6 missing removal", manifest(6, exclusion), "schemaVersion 6 requires original removal identity"},
		{"v6 missing identity", manifest(6, removal), "invalid original removal identity"},
		{"v6 null identity", manifest(6, strings.Replace(withIdentity, identity, "null", 1)), "invalid original removal identity"},
		{"v6 missing device", manifest(6, strings.Replace(withIdentity, `"device":12,`, "", 1)), "originalRemoval.device must be present and non-null"},
		{"v6 null device", manifest(6, strings.Replace(withIdentity, `"device":12`, `"device":null`, 1)), "originalRemoval.device must be present and non-null"},
		{"v6 missing inode", manifest(6, strings.Replace(withIdentity, `"inode":34,`, "", 1)), "invalid original removal identity"},
		{"v6 identity on splice", manifest(6, strings.Replace(withIdentity, `"remove"`, `"splice"`, 1)), "only valid for file removal"},
		{"v6 duplicate arrays", `{"schemaVersion":6,"id":"fixture","entries":[` + withIdentity + `],"entries":[` + removal + `]}`, "requires exactly one entries array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeJournal("fixture", "fixture", []byte(tc.data), nil)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got.SchemaVersion == 6 && got.Entries[0].OriginalRemoval == nil {
					t.Fatal("v6 reader lost original removal identity")
				}
				return
			}
			var conflict *RecoveryConflictError
			if !errors.As(err, &conflict) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("decode error = %v, want recovery conflict containing %q", err, tc.want)
			}
		})
	}
}

func TestVersionSevenJournalAcceptsAppliedRollbackProof(t *testing.T) {
	before, after := contentHash([]byte("before")), contentHash([]byte("after"))
	change := journalEntry{Path: "agents.yaml", BeforeExists: true, BeforeHash: before, BeforeSize: 6,
		BeforeMode: 0o644, BeforeImage: "before/000000", AfterExists: true, AfterHash: after, AfterMode: 0o644}
	receipt := change
	receipt.Path, receipt.BeforeImage = appliedReceiptPath, "before/000001"
	generation := fileGeneration{Device: 1, Inode: 2, Ctime: 3}
	manifest := journalManifest{SchemaVersion: 7, ID: "fixture", Entries: []journalEntry{
		{Path: ".agents/vendor/zeta/alpha", Operation: vendorCleanup, BeforeExists: true, BeforeHash: before},
		change, receipt,
	}, RetainedLock: &cleanupLockProof{Hash: before, Mode: 0o640}, AppliedRollback: &journalAppliedRollback{
		Forward: generation, Targets: map[string]fileGeneration{".cursor/rules/acr__example.mdc": generation},
	}}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeJournal(manifest.ID, manifest.ID, data, nil)
	if err != nil || decoded.SchemaVersion != 7 || decoded.RetainedLock == nil || decoded.AppliedRollback == nil {
		t.Fatalf("v7 did not decode both proofs: %+v (%v)", decoded, err)
	}
}

// Version 1 is the journal that releases without vendor entries read and write.
func TestVersionOneJournalStillRecovers(t *testing.T) {
	project := t.TempDir()
	before, after := []byte("schemaVersion: 2\nagents: [codex]\n"), []byte("schemaVersion: 2\nagents: [claude-code]\n")
	if err := os.WriteFile(filepath.Join(project, "agents.yaml"), after, 0o644); err != nil {
		t.Fatal(err)
	}
	writeJournalFixture(t, project, journalManifest{SchemaVersion: 1, ID: "released", Entries: []journalEntry{{
		Path: "agents.yaml", BeforeExists: true, BeforeHash: contentHash(before), BeforeSize: int64(len(before)), BeforeMode: 0o644,
		BeforeImage: "before/000000", AfterExists: true, AfterHash: contentHash(after), AfterMode: 0o644,
	}}}, before)
	if err := RecoverTransactions(t.Context(), project); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(filepath.Join(project, "agents.yaml")); err != nil || string(content) != string(before) {
		t.Fatalf("recovered agents.yaml = %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(project, transactionDirectory, "released")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered journal remains: %v", err)
	}
}

func TestJournalVersionIdentifiesVendorEntries(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, transactionDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	install := VendorTreeChanges{Installs: []VendorTreeInstall{{
		Path: ".agents/vendor/zeta/alpha", Files: []VendorTreeFile{{Path: "rules/rule.md", Content: []byte("rule\n"), Mode: 0o644}},
	}}}
	for _, test := range []struct {
		name    string
		vendors VendorTreeChanges
		version int
	}{
		{name: "realization only", version: journalSchemaVersion},
		{name: "vendor promotion", vendors: install, version: vendorJournalSchemaVersion},
	} {
		t.Run(test.name, func(t *testing.T) {
			claim, err := claimTransactions(project)
			if err != nil {
				t.Fatal(err)
			}
			id, err := createJournal(t.Context(), claim, nil, test.vendors, nil)
			if closeErr := claim.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			journalDir := filepath.Join(project, transactionDirectory, id)
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(journalDir)
			manifest, err := loadJournal(project, id)
			if err != nil || manifest.SchemaVersion != test.version {
				t.Fatalf("journal version = %d, %v; want %d", manifest.SchemaVersion, err, test.version)
			}
			if test.version == journalSchemaVersion {
				return
			}
			// The version 1 contract has no vendor operations to recover.
			manifest.SchemaVersion = journalSchemaVersion
			encoded, err := marshalJournal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(journalDir, journalManifestFilename), encoded, 0o600); err != nil {
				t.Fatal(err)
			}
			var conflict *RecoveryConflictError
			if err := RecoverTransactions(t.Context(), project); !errors.As(err, &conflict) {
				t.Fatalf("version 1 vendor journal error = %v, want RecoveryConflictError", err)
			}
			if _, err := os.Stat(filepath.Join(journalDir, vendorStageName(0))); err != nil {
				t.Fatalf("rejected journal lost its staged package: %v", err)
			}
		})
	}
}
