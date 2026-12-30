// Package producerconvert plans deterministic ACR-only producer migrations.
package producerconvert

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

const ReceiptPath = ".acr-producer-migration.json"
const transactionPath = ".acr-producer-transaction"

// Options binds a clean migration to its selected source and explicit target.
type Options struct {
	PackageRoot     string `json:"packageRoot"`
	Repository      string `json:"repository"`
	PackageVersion  string `json:"packageVersion,omitempty"`
	ConversionInput string `json:"-"`
	DryRun          bool   `json:"-"`
}

// Change is an exact before/after diff, including deletions and permission bits.
// Before and After hold the original bytes, including non-UTF-8 content.
type Change struct {
	Path       string `json:"path"`
	Operation  string `json:"operation"`
	Before     string `json:"before"`
	After      string `json:"after"`
	BeforeMode uint32 `json:"beforeMode"`
	AfterMode  uint32 `json:"afterMode"`
	Diff       string `json:"diff"`
	Redacted   bool   `json:"redacted,omitempty"`

	retiredExample   bool
	automaticArchive bool
}

// MarshalJSON retains the v1 text fields and adds exact bytes for each image
// that JSON renders with replacement characters.
func (c Change) MarshalJSON() ([]byte, error) {
	type change Change
	wire := struct {
		change
		BeforeBase64 []byte `json:"beforeBase64,omitempty"`
		AfterBase64  []byte `json:"afterBase64,omitempty"`
	}{change: change(c)}
	if !utf8.ValidString(c.Before) {
		wire.BeforeBase64 = []byte(c.Before)
	}
	if !utf8.ValidString(c.After) {
		wire.AfterBase64 = []byte(c.After)
	}
	return json.Marshal(wire)
}

type Blocker struct {
	textReason  string
	Path        string   `json:"path"`
	Reason      string   `json:"reason"`
	Lines       []int    `json:"lines,omitempty"`
	InputFields []string `json:"inputFields,omitempty"`
	Remedy      string   `json:"remedy"`
}

type Report struct {
	ReportVersion  int                          `json:"reportVersion"`
	DryRun         bool                         `json:"dryRun"`
	Wrote          bool                         `json:"wrote"`
	Current        bool                         `json:"current"`
	RepositoryRoot string                       `json:"repositoryRoot"`
	SourcePackage  string                       `json:"sourcePackage"`
	SourceVersion  string                       `json:"sourceVersion"`
	Package        string                       `json:"package"`
	Version        string                       `json:"version"`
	Manifest       string                       `json:"manifest"`
	Receipt        string                       `json:"receipt"`
	Artifacts      []tesslplugin.ArtifactRecord `json:"artifacts"`
	PublishedFiles []string                     `json:"publishedFiles"`
	Changes        []Change                     `json:"changes"`
	Blockers       []Blocker                    `json:"blockers"`
	Notes          []string                     `json:"notes"`
}

type Error struct {
	RepositoryMismatch bool
	Code               string
	Path               string
	TextReason         string
	Reason             string
	InputField         string
}

func (e *Error) Error() string {
	if e.InputField != "" && e.InputField != e.Path {
		return fmt.Sprintf("%s (%s): %s", e.Path, e.InputField, e.Reason)
	}
	return fmt.Sprintf("%s: %s", e.Path, e.Reason)
}
func refuse(code, path, reason string, advice ...string) *Error {
	lines := append([]string{reason}, advice...)
	legacy := strings.Join(lines, "; ")
	for i, line := range lines {
		lines[i] = diagnostic.Escape(line)
	}
	return &Error{Code: code, Path: path, Reason: legacy, TextReason: strings.Join(lines, "\n")}
}

func FormatText(r Report) string {
	var b strings.Builder
	if len(r.Blockers) != 0 {
		b.WriteString("Clean conversion refused before writes:\n")
		for _, v := range r.Blockers {
			fmt.Fprintf(&b, "  %s", v.Path)
			for i, line := range v.Lines {
				if i == 0 {
					fmt.Fprintf(&b, ":%d", line)
				} else {
					fmt.Fprintf(&b, ",%d", line)
				}
			}
			if len(v.InputFields) > 0 {
				fmt.Fprintf(&b, " (%s)", strings.Join(v.InputFields, ", "))
			}
			reason := v.textReason
			if reason == "" {
				reason = diagnostic.Escape(v.Reason)
			}
			fmt.Fprintf(&b, ": %s\n    %s\n", strings.ReplaceAll(reason, "\n", "\n    "), diagnostic.Escape(v.Remedy))
		}
		return b.String()
	}
	action := "Converted"
	if r.Current && len(r.Changes) != 0 {
		action = "Updated receipt for"
		if r.DryRun || !r.Wrote {
			action = "Would update receipt for"
		}
	} else if r.Current {
		action = "Already current"
	} else if r.DryRun {
		action = "Would convert"
	}
	fmt.Fprintf(&b, "%s %s %s → %s %s\nroot: %s\n", action, r.SourcePackage, r.SourceVersion, r.Package, r.Version, r.RepositoryRoot)
	if r.DryRun && !r.Current {
		b.WriteString("Tessl conversion preview. Nothing was written or published.\n")
		for _, c := range r.Changes {
			fmt.Fprintf(&b, "Would %s %s.\n", c.Operation, c.Path)
		}
	}
	for _, n := range r.Notes {
		fmt.Fprintln(&b, n)
	}
	for _, c := range r.Changes {
		if c.Path == ReceiptPath && r.DryRun && !r.Current {
			continue
		}
		fmt.Fprintf(&b, "%s %s (mode %04o → %04o)\n", c.Operation, c.Path, c.BeforeMode, c.AfterMode)
		if c.Path != ReceiptPath {
			b.WriteString(c.Diff)
		}
		if c.Redacted {
			switch {
			case c.retiredExample:
				b.WriteString("Environment example content omitted.\n")
			case c.automaticArchive:
				b.WriteString("Change content omitted.\n")
			default:
				b.WriteString("Reviewed replacement content omitted.\n")
			}
		}
	}
	b.WriteString("Package inventory:\n")
	for _, f := range r.PublishedFiles {
		fmt.Fprintf(&b, "  %s\n", f)
	}
	return b.String()
}

func exactDiff(name, before, after string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", name, name)
	lines := func(body string) (int, int) {
		if body == "" {
			return 0, 0
		}
		n := strings.Count(body, "\n")
		if !strings.HasSuffix(body, "\n") {
			n++
		}
		return 1, n
	}
	oldStart, oldCount := lines(before)
	newStart, newCount := lines(after)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	for _, part := range []struct{ prefix, body string }{{"-", before}, {"+", after}} {
		if part.body == "" {
			continue
		}
		lines := strings.SplitAfter(part.body, "\n")
		for _, line := range lines {
			if line != "" {
				b.WriteString(part.prefix + line)
				if !strings.HasSuffix(line, "\n") {
					b.WriteString("\n\\ No newline at end of file\n")
				}
			}
		}
	}
	return b.String()
}
