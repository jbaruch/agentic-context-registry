package main

import (
	"fmt"
	"sort"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// journeyKind separates the two obligations every executable leaf carries: it
// has to do something useful, and it has to refuse something it should not do.
// A refusal cannot stand in for a success, which is what makes a suite of
// empty-project smoke tests fail this gate instead of satisfying it.
type journeyKind string

const (
	journeySuccess journeyKind = "success"
	journeyRefusal journeyKind = "refusal"
)

// journeyCase is one runnable journey. run executes real argv against a real
// fixture and returns how many positive outcomes it asserted: dependencies
// locked, artifacts written, updates applied, targets removed, packages
// converted, refusals proven. Returning zero fails the case, so a journey
// cannot register coverage by naming a command and asserting nothing.
type journeyCase struct {
	leaf string
	name string
	kind journeyKind
	run  func(*testing.T) int
}

// cliJourneys is the coverage table. Adding a public command or subcommand
// without adding an entry here fails TestCLIJourneyInventory.
func cliJourneys() []journeyCase {
	var cases []journeyCase
	cases = append(cases, metaJourneys()...)
	cases = append(cases, skillJourneys()...)
	cases = append(cases, consumerJourneys()...)
	cases = append(cases, stateJourneys()...)
	cases = append(cases, realizeAfterJourneys()...)
	cases = append(cases, producerJourneys()...)
	cases = append(cases, streamJourneys()...)
	cases = append(cases, terminalJourneys()...)
	return cases
}

// TestCLIJourneyInventory runs every journey and then holds the results
// against the production command inventory. It is the whole acceptance suite's
// entry point: the journeys are the evidence and this is the gate.
func TestCLIJourneyInventory(t *testing.T) {
	cases := cliJourneys()
	evidence := map[string]map[journeyKind]int{}
	for _, journey := range cases {
		journey := journey
		t.Run(journey.leaf+"/"+journey.name, func(t *testing.T) {
			outcomes := journey.run(t)
			if outcomes <= 0 {
				t.Fatalf("journey %s/%s asserted no positive outcome", journey.leaf, journey.name)
			}
			if evidence[journey.leaf] == nil {
				evidence[journey.leaf] = map[journeyKind]int{}
			}
			evidence[journey.leaf][journey.kind] += outcomes
		})
	}

	if duplicates := duplicateJourneyNames(cases); len(duplicates) != 0 {
		t.Errorf("duplicate journey names: %v", duplicates)
	}
	for _, complaint := range journeyCoverageComplaints(leafNames(cli.Leaves()), cases, evidence) {
		t.Error(complaint)
	}
}

// leafNames renders an inventory the way the gate compares it.
func leafNames(leaves []cli.Leaf) []string {
	names := make([]string, 0, len(leaves))
	for _, leaf := range leaves {
		names = append(names, leaf.String())
	}
	return names
}

// journeyCoverageComplaints reports every way the coverage table and the
// command inventory disagree.
func journeyCoverageComplaints(leaves []string, cases []journeyCase, evidence map[string]map[journeyKind]int) []string {
	registered := map[string]bool{}
	for _, leaf := range leaves {
		registered[leaf] = true
	}
	var complaints []string
	for _, journey := range cases {
		if journey.run == nil {
			complaints = append(complaints, fmt.Sprintf("journey %s/%s has no runnable function", journey.leaf, journey.name))
		}
		if !registered[journey.leaf] {
			complaints = append(complaints, fmt.Sprintf("journey %s/%s covers %q, which is not a command any user can run", journey.leaf, journey.name, journey.leaf))
		}
	}
	for _, leaf := range leaves {
		proven := evidence[leaf]
		if proven[journeySuccess] <= 0 {
			complaints = append(complaints, fmt.Sprintf("no journey proved a successful outcome for %q", leaf))
		}
		if proven[journeyRefusal] <= 0 {
			complaints = append(complaints, fmt.Sprintf("no journey proved a refusal for %q", leaf))
		}
	}
	sort.Strings(complaints)
	return complaints
}

func duplicateJourneyNames(cases []journeyCase) []string {
	seen := map[string]bool{}
	var duplicates []string
	for _, journey := range cases {
		name := journey.leaf + "/" + journey.name
		if seen[name] {
			duplicates = append(duplicates, name)
		}
		seen[name] = true
	}
	return duplicates
}
