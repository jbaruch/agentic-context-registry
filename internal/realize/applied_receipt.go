package realize

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// AppliedReceipt belongs to this service, not the dependency lock. It records
// what this checkout applied before Git can replace the committed ledger.
type AppliedReceipt struct {
	SchemaVersion int                `json:"schema_version"`
	Ledger        Ledger             `json:"ledger"`
	Checkout      checkoutIdentity   `json:"checkout"`
	Files         []appliedFile      `json:"files"`
	LocalLockHash string             `json:"local_lock_hash,omitempty"`
	Directories   []directoryBinding `json:"directories,omitempty"`
}

type checkoutIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type appliedFile struct {
	Path          string `json:"path"`
	Device        uint64 `json:"device"`
	Inode         uint64 `json:"inode"`
	Size          int64  `json:"size"`
	ModSeconds    int64  `json:"mtime_seconds"`
	ModNanos      int64  `json:"mtime_nanos"`
	ChangeSeconds int64  `json:"ctime_seconds"`
	ChangeNanos   int64  `json:"ctime_nanos"`
}

// DecodeAppliedReceipt validates the exact local receipt format.
func DecodeAppliedReceipt(data []byte) (Ledger, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := walkApplied(decoder, "receipt"); err != nil {
		return Ledger{}, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Ledger{}, fmt.Errorf("receipt must contain exactly one JSON object")
	}
	var receipt AppliedReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return Ledger{}, err
	}
	if receipt.LocalLockHash != "" && receipt.SchemaVersion != 4 {
		return Ledger{}, fmt.Errorf("unexpected local lock hash in receipt version %d", receipt.SchemaVersion)
	}
	switch receipt.SchemaVersion {
	case 2:
		if receipt.Directories != nil {
			return Ledger{}, fmt.Errorf("version 2 receipts cannot contain directory bindings")
		}
	case 3:
		if !validDirectoryBindings(receipt.Directories) {
			return Ledger{}, fmt.Errorf("invalid or missing receipt directory bindings")
		}
	case 4:
		if receipt.LocalLockHash == "" || (receipt.Directories != nil && !validDirectoryBindings(receipt.Directories)) {
			return Ledger{}, fmt.Errorf("invalid local lock evidence or directory bindings")
		}
	default:
		return Ledger{}, fmt.Errorf("unsupported or missing schema_version %d", receipt.SchemaVersion)
	}
	if err := ValidateLedger(receipt.Ledger); err != nil {
		return Ledger{}, err
	}
	seen := make(map[string]bool, len(receipt.Files))
	for _, file := range receipt.Files {
		if seen[file.Path] || file.Size < 0 || file.ModNanos < 0 || file.ModNanos >= 1e9 || file.ChangeNanos < 0 || file.ChangeNanos >= 1e9 {
			return Ledger{}, fmt.Errorf("invalid or duplicate receipt file binding %q", file.Path)
		}
		seen[file.Path] = true
	}
	if len(seen) != len(receipt.Ledger.Targets) {
		return Ledger{}, fmt.Errorf("receipt file bindings must match ledger targets")
	}
	for _, target := range receipt.Ledger.Targets {
		if !seen[target.Path] {
			return Ledger{}, fmt.Errorf("missing receipt file binding %q", target.Path)
		}
		if target.Ownership != OwnershipGenerated {
			return Ledger{}, fmt.Errorf("receipt target %q must be generated-only", target.Path)
		}
		for _, entry := range target.Entries {
			if entry.ArtifactKind == ArtifactFile && target.OutputHash != entry.ManagedHash {
				return Ledger{}, fmt.Errorf("receipt target %q outputHash must match its file managedHash", target.Path)
			}
		}
	}
	return receipt.Ledger, nil
}

// Walk the finite receipt schema before typed decoding: encoding/json alone
// accepts duplicate/case-folded names and null scalars as valid struct input.
func walkApplied(decoder *json.Decoder, shape string) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	var fields map[string]string
	switch shape {
	case "receipt":
		fields = map[string]string{"schema_version": "number", "ledger": "ledger", "checkout": "checkout", "files": "files", "directories": "directories", "local_lock_hash": "hash"}
	case "checkout":
		fields = map[string]string{"device": "number", "inode": "number"}
	case "file":
		fields = map[string]string{"path": "string", "device": "number", "inode": "number", "size": "number", "mtime_seconds": "number", "mtime_nanos": "number", "ctime_seconds": "number", "ctime_nanos": "number"}
	case "directory":
		fields = map[string]string{"path": "string", "device": "number", "inode": "number", "birth_seconds": "number", "birth_nanos": "number"}
	case "ledger":
		fields = map[string]string{"schemaVersion": "number", "targets": "targets"}
	case "target":
		fields = map[string]string{"path": "string", "owner": "string", "mode": "number", "ownership": "string", "outputHash": "string", "excluded": "bool", "entries": "entries"}
	case "entry":
		fields = map[string]string{"source": "string", "artifactId": "string", "artifactKind": "string", "sourcePath": "string", "adapter": "string", "adapterVersion": "string", "managedHash": "string"}
	case "targets", "entries", "files", "directories":
		if token != json.Delim('[') {
			return fmt.Errorf("%s must be an array", shape)
		}
		item := "target"
		if shape == "entries" {
			item = "entry"
		} else if shape == "files" {
			item = "file"
		} else if shape == "directories" {
			item = "directory"
		}
		for decoder.More() {
			if err := walkApplied(decoder, item); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	case "hash":
		if value, ok := token.(string); !ok || !validHash(value) {
			return fmt.Errorf("invalid local lock hash")
		}
		return nil
	case "string":
		if _, ok := token.(string); !ok {
			return fmt.Errorf("receipt value must be a string")
		}
		return nil
	case "number":
		if _, ok := token.(json.Number); !ok {
			return fmt.Errorf("receipt value must be a number")
		}
		return nil
	case "bool":
		if _, ok := token.(bool); !ok {
			return fmt.Errorf("receipt value must be a boolean")
		}
		return nil
	}
	if token != json.Delim('{') {
		return fmt.Errorf("%s must be an object", shape)
	}
	seen := make(map[string]bool, len(fields))
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		name, ok := key.(string)
		if !ok || fields[name] == "" || seen[name] {
			return fmt.Errorf("unknown or duplicate %s key %q", shape, key)
		}
		seen[name] = true
		if err := walkApplied(decoder, fields[name]); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	for name := range fields {
		optional := (shape == "receipt" && (name == "directories" || name == "local_lock_hash")) || (shape == "ledger" && name == "targets") || (shape == "target" && (name == "owner" || name == "excluded"))
		if !optional && !seen[name] {
			return fmt.Errorf("missing %s key %q", shape, name)
		}
	}
	return nil
}

// BoundAppliedReceipt provides comparison evidence only. An unavailable or changed binding
// leaves the committed ledger's comparison in force for that target.
func BoundAppliedReceipt(root *os.Root, data []byte) (Ledger, error) {
	ledger, err := DecodeAppliedReceipt(data)
	if err != nil {
		return Ledger{}, err
	}
	// Validate the entire receipt's canonical destinations before discarding
	// stale bindings; invalid aliases must never be salvaged as partial evidence.
	if _, _, err := RootComparisonLedger(root, Ledger{SchemaVersion: ledger.SchemaVersion}, ledger); err != nil {
		return Ledger{}, err
	}
	var receipt AppliedReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return Ledger{}, err
	}
	checkout, ok := appliedCheckout(root)
	eligible := Ledger{SchemaVersion: ledger.SchemaVersion}
	if !ok || checkout != receipt.Checkout {
		return eligible, nil
	}
	bindings := make(map[string]appliedFile, len(receipt.Files))
	for _, file := range receipt.Files {
		bindings[file.Path] = file
	}
	for _, target := range ledger.Targets {
		live, ok := statAppliedFile(root, target.Path)
		if ok && live == bindings[target.Path] {
			eligible.Targets = append(eligible.Targets, target)
		}
	}
	return eligible, nil
}

func appliedCheckout(root *os.Root) (checkoutIdentity, bool) {
	info, err := root.Stat(".")
	if err != nil {
		return checkoutIdentity{}, false
	}
	file, ok := AppliedFileMetadata(info)
	return checkoutIdentity{Device: file.Device, Inode: file.Inode}, ok
}

func statAppliedFile(root *os.Root, name string) (appliedFile, bool) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return appliedFile{}, false
	}
	file, ok := AppliedFileMetadata(info)
	file.Path = name
	return file, ok
}

// MatchesAppliedLocalLock checks a reconstructed lock against the last full
// local realization of this checkout. Directory grants are checked separately.
func MatchesAppliedLocalLock(root *os.Root, data, lock []byte) bool {
	if _, err := DecodeAppliedReceipt(data); err != nil {
		return false
	}
	var receipt AppliedReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return false
	}
	checkout, ok := appliedCheckout(root)
	return ok && receipt.Checkout == checkout && receipt.LocalLockHash == contentHash(lock)
}

// EncodeAppliedReceipt records the current bindings for matching generated targets.
func EncodeAppliedReceipt(root *os.Root, ledger Ledger) ([]byte, error) {
	return encodeAppliedReceipt(root, ledger, nil, nil)
}

func encodeAppliedReceipt(root *os.Root, ledger Ledger, directories []directoryBinding, localLock []byte) ([]byte, error) {
	checkout, available := appliedCheckout(root)
	receipt := AppliedReceipt{SchemaVersion: 2, Checkout: checkout, Files: []appliedFile{}}
	if available {
		if len(directories) != 0 {
			receipt.SchemaVersion, receipt.Directories = 3, directories
		}
		if localLock != nil {
			receipt.SchemaVersion, receipt.LocalLockHash = 4, contentHash(localLock)
		}
		for _, target := range ledger.Targets {
			before, ok := statAppliedFile(root, target.Path)
			if !ok {
				continue
			}
			file, exists, err := ReadRootStateFile(root, target.Path)
			if err != nil {
				return nil, err
			}
			after, ok := statAppliedFile(root, target.Path)
			if !ok || before != after || !exists || contentHash(file.Content) != target.OutputHash || file.Mode != target.Mode {
				continue
			}
			receipt.Ledger.Targets = append(receipt.Ledger.Targets, target)
			receipt.Files = append(receipt.Files, after)
		}
	}
	receipt.Ledger.SchemaVersion = receipt.Ledger.RequiredSchemaVersion()
	data, err := json.MarshalIndent(receipt, "", "  ")
	return append(data, '\n'), err
}
