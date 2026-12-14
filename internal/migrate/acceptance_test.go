package migrate

import (
	"strings"
	"testing"
)

func reviewedInventory() Report {
	return Report{
		Packages: []PackageReport{{
			Name: "example/alpha", TesslIdentity: "example/alpha", Version: "1.0.0",
			Artifacts: []ArtifactReport{
				{ID: "always-rule", Kind: kindRule, Classification: classMigratable, Digest: "sha256:rule", Lossy: []string{"description"}},
				{ID: "review-change", Kind: kindSkill, Classification: classMigratable, Digest: "sha256:skill"},
				{ID: "unstable", Kind: kindSkill, Classification: classAmbiguous, Digest: "sha256:unstable"},
			},
		}},
	}
}

func reviewedDiffs() []EffectiveDiff {
	return []EffectiveDiff{
		{EffectiveKey: EffectiveKey{Package: "example/alpha", Kind: kindRule, ID: "always-rule"}, Reason: DiffLossy, TesslDigest: "sha256:rule", ACRDigest: "sha256:rule"},
		{EffectiveKey: EffectiveKey{Package: "example/alpha", Kind: kindSkill, ID: "review-change"}, Reason: DiffBody, TesslDigest: "sha256:skill", ACRDigest: "sha256:other"},
	}
}

func reviewedBindings() []AcceptedBinding {
	return []AcceptedBinding{{
		From: "example/alpha", TesslVersion: "1.0.0", TesslDigest: "sha256:package",
		Source: "github:example/alpha", Requested: "latest", Commit: strings.Repeat("a", 40), ContentHash: "sha256:content",
	}}
}

func TestAcceptedChangesSelectReviewableDifferencesOnly(t *testing.T) {
	t.Parallel()

	inventory := reviewedInventory()
	inventory.Packages[0].Artifacts = append(inventory.Packages[0].Artifacts,
		ArtifactReport{ID: "existing-hook", Kind: kindHook, Classification: classMigratable, Digest: "sha256:hook"})

	diffs := append(reviewedDiffs(),
		EffectiveDiff{EffectiveKey: EffectiveKey{Package: "example/alpha", Kind: kindRule, ID: "always-rule"}, Reason: DiffActivation},
		EffectiveDiff{EffectiveKey: EffectiveKey{Package: "example/alpha", Kind: kindHook, ID: "new-hook"}, Reason: DiffMissingInTessl},
		EffectiveDiff{EffectiveKey: EffectiveKey{Package: "example/alpha", Kind: kindHook, ID: "existing-hook"}, Reason: DiffEvent},

		EffectiveDiff{EffectiveKey: EffectiveKey{Package: "example/alpha", Kind: kindSkill, ID: "retired"}, Reason: DiffMissingInACR},
		EffectiveDiff{EffectiveKey: EffectiveKey{Package: "example/alpha", Kind: kindSkill, ID: "unstable"}, Reason: DiffBody},
	)

	changes := AcceptedChanges(inventory, diffs)

	got := make([]string, 0, len(changes))
	for _, change := range changes {
		got = append(got, change.Kind+"/"+change.ID+"/"+change.Reason)
	}
	want := []string{"rule/always-rule/lossy", "skill/review-change/body", "rule/always-rule/activation", "hook/new-hook/missing-in-tessl", "hook/existing-hook/event"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("acceptable changes = %q, want %q", got, want)
	}
	if changes[0].Detail != "description" {
		t.Fatalf("lossy detail = %q, want the reported loss", changes[0].Detail)
	}
}

func TestAcceptanceTokenIsDeterministicAndOrderIndependent(t *testing.T) {
	t.Parallel()

	changes := AcceptedChanges(reviewedInventory(), reviewedDiffs())
	first, err := NewAcceptance(reviewedBindings(), changes)
	if err != nil {
		t.Fatal(err)
	}
	if first.Token == "" || !strings.HasPrefix(first.Token, AcceptanceTokenPrefix) || first.SchemaVersion != AcceptanceSchemaVersion {
		t.Fatalf("invalid acceptance envelope: %+v", first)
	}
	changedDetail := append([]AcceptedChange(nil), changes...)
	changedDetail[0].Detail = "apply-to-prose"
	installed, replacement := reviewedBindings(), reviewedBindings()
	installed[0].TesslDigest = "sha256:reinstalled"
	replacement[0].Commit = strings.Repeat("b", 40)
	for _, tc := range []struct {
		name     string
		bindings []AcceptedBinding
		changes  []AcceptedChange
		wantSame bool
	}{
		{name: "reordered", bindings: reviewedBindings(), changes: []AcceptedChange{changes[1], changes[0]}, wantSame: true},
		{name: "installed digest", bindings: installed, changes: changes},
		{name: "replacement commit", bindings: replacement, changes: changes},
		{name: "review detail", bindings: reviewedBindings(), changes: changedDetail},
		{name: "dropped change", bindings: reviewedBindings(), changes: changes[:1]},
		{name: "no changes", bindings: reviewedBindings()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewAcceptance(tc.bindings, tc.changes)
			if err != nil {
				t.Fatal(err)
			}
			if len(tc.changes) == 0 {
				if got.Token != "" || got.Grants().Covers(changes[0].Package, changes[0].Kind, changes[0].ID) {
					t.Fatalf("empty review issued acceptance: %+v", got)
				}
				return
			}
			if got.Token == "" || (got.Token == first.Token) != tc.wantSame {
				t.Fatalf("token = %q, base = %q, want same = %t", got.Token, first.Token, tc.wantSame)
			}
		})
	}
}

func TestGrantsCoverOnlyTheListedArtifacts(t *testing.T) {
	t.Parallel()

	acceptance, err := NewAcceptance(reviewedBindings(), AcceptedChanges(reviewedInventory(), reviewedDiffs()))
	if err != nil {
		t.Fatal(err)
	}
	granted := acceptance.Grants()
	if !granted.Covers("example/alpha", kindRule, "always-rule") || !granted.Covers("example/alpha", kindSkill, "review-change") {
		t.Fatal("the listed artifacts are not covered")
	}
	for _, absent := range [][3]string{
		{"example/alpha", kindSkill, "unstable"},
		{"example/alpha", kindRule, "review-change"},
		{"other/alpha", kindRule, "always-rule"},
	} {
		if granted.Covers(absent[0], absent[1], absent[2]) {
			t.Fatalf("%v is covered by an acceptance that never listed it", absent)
		}
	}
	if (AcceptedSet{}).Covers("example/alpha", kindRule, "always-rule") {
		t.Fatal("the zero set covers an artifact")
	}
}

// packageDigest fails the test rather than returning an error, so every
// caller below reads as the single value the assertion is about.
func packageDigest(t *testing.T, report Report, identity string) string {
	t.Helper()
	digest, err := PackageEffectiveDigest(report, identity)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestPackageEffectiveDigestTracksTheReportedEvidence(t *testing.T) {
	t.Parallel()

	base := packageDigest(t, reviewedInventory(), "example/alpha")
	if base == "" {
		t.Fatal("digest is empty")
	}
	if packageDigest(t, reviewedInventory(), "example/alpha") != base {
		t.Fatal("digest is not deterministic")
	}
	if packageDigest(t, reviewedInventory(), "example/beta") == base {
		t.Fatal("an unrelated package shares the digest")
	}
	for name, mutate := range map[string]func(*Report){
		"body":  func(report *Report) { report.Packages[0].Artifacts[0].Digest = "sha256:rewritten" },
		"lossy": func(report *Report) { report.Packages[0].Artifacts[0].Lossy = nil },
		"added": func(report *Report) {
			report.Packages[0].Artifacts = append(report.Packages[0].Artifacts, ArtifactReport{ID: "extra", Kind: kindSkill, Digest: "sha256:extra"})
		},
		"classification": func(report *Report) { report.Packages[0].Artifacts[1].Classification = classUnsupported },
		"event":          func(report *Report) { report.Packages[0].Artifacts[1].Event = "session-start" },
		"activationMode": func(report *Report) {
			report.Packages[0].Artifacts[0].Activation = &ActivationReport{Mode: "paths", Paths: []string{"docs/**"}}
		},
		"activationPaths": func(report *Report) {
			report.Packages[0].Artifacts[2].Activation = &ActivationReport{Mode: "paths", Paths: []string{"secrets/**"}}
		},
		"droppedProse": func(report *Report) {
			report.Packages[0].Artifacts[0].Lossy = []string{droppedProse("when editing production credentials")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			inventory := reviewedInventory()
			mutate(&inventory)
			if packageDigest(t, inventory, "example/alpha") == base {
				t.Fatalf("%s did not change the package digest", name)
			}
		})
	}
	for _, tc := range []struct {
		name                                           string
		leftPaths, rightPaths, leftLosses, rightLosses []string
		same                                           bool
	}{
		{name: "array order", leftPaths: []string{"a", "b"}, rightPaths: []string{"b", "a"},
			leftLosses: []string{lossyDescription, droppedProse("after review")}, rightLosses: []string{droppedProse("after review"), lossyDescription}, same: true},
		{name: "comma within glob", leftPaths: []string{"a,b", "c"}, rightPaths: []string{"a", "b,c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			left, right := reviewedInventory(), reviewedInventory()
			leftArtifact, rightArtifact := &left.Packages[0].Artifacts[0], &right.Packages[0].Artifacts[0]
			leftArtifact.Activation = &ActivationReport{Mode: "paths", Paths: tc.leftPaths}
			rightArtifact.Activation = &ActivationReport{Mode: "paths", Paths: tc.rightPaths}
			leftArtifact.Lossy, rightArtifact.Lossy = tc.leftLosses, tc.rightLosses
			if same := packageDigest(t, left, "example/alpha") == packageDigest(t, right, "example/alpha"); same != tc.same {
				t.Errorf("digest equality = %t, want %t", same, tc.same)
			}
		})
	}

}
