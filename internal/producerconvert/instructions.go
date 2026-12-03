package producerconvert

import (
	"bytes"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

type instructionReplacement struct{ before, after string }

type instructionEdit struct {
	span sourceSpan
	text string
}

func bindSelfInstall(repository string, mapped manifest.Manifest) instructionReplacement {
	name, ok := strings.CutPrefix(repository, "https://github.com/")
	if !ok || name != mapped.Name || repository != mapped.Source.Repository {
		return instructionReplacement{}
	}
	destination, err := dependency.ParseSource("github:" + name)
	if err != nil {
		return instructionReplacement{}
	}
	source, err := dependency.ParseVendorSource("vendor:" + mapped.Source.TesslIdentity)
	if err != nil {
		return instructionReplacement{}
	}
	return instructionReplacement{"tessl install " + source.FullName(), "acr install " + destination.String()}
}

// Mask only for checking. Preserve newlines and byte offsets for refusals.
func mask(data []byte) {
	for i, b := range data {
		if b != '\n' && b != '\r' {
			data[i] = ' '
		}
	}
}

func isShellSource(name string, data []byte) bool {
	if path.Ext(name) == ".sh" {
		return true
	}
	firstLine, _, _ := bytes.Cut(data, []byte("\n"))
	declaration, ok := bytes.CutPrefix(firstLine, []byte("#!"))
	if !ok {
		return false
	}
	// Match the sh and bash declarations historically recognized by migration.
	switch strings.Join(strings.Fields(string(declaration)), " ") {
	case "/bin/sh", "/usr/bin/sh", "/usr/bin/env sh", "/bin/bash", "/usr/bin/bash", "/usr/bin/env bash":
		return true
	default:
		return false
	}
}

func inspectInstructions(name string, state fileState, notice, rootPackage, checkoutIgnore bool, checked ...sourceSpan) ([]byte, *sourceProblem) {
	return inspectInstructionsWithInstall(name, state, notice, rootPackage, checkoutIgnore, instructionReplacement{}, checked...)
}

func inspectInstructionsWithInstall(name string, state fileState, notice, rootPackage, checkoutIgnore bool, selfInstall instructionReplacement, checked ...sourceSpan) ([]byte, *sourceProblem) {
	data := state.Content
	if checkoutIgnore {
		return data, nil // Git interprets this file as comments and ignore patterns.
	}
	check := bytes.Clone(data)
	runtime := state.Mode&0o111 != 0 || semanticScope(name) != "instructions"
	for _, span := range checked {
		mask(check[span.start:span.end])
	}
	findings := make(map[int]string)
	var metadata []sourceSpan
	var edits []instructionEdit
	allowURLs := func(span sourceSpan) {
		for _, match := range publicRepositoryURLs.FindAllIndex(check[span.start:span.end], -1) {
			start, end := span.start+match[0], span.start+match[1]
			if len(findings) != 0 {
				allowLiteralURL(data[start:end], start, findings)
			}
			mask(check[start:end])
		}
	}
	// Inline and fence callbacks visit disjoint occurrences in document order.
	// Check each intervening prose fragment separately so an operation cannot
	// be assembled across a command the Markdown parser already classified.
	proseStart := 0
	checkBefore := func(span sourceSpan) {
		if notice || !runtime {
			allowURLs(sourceSpan{proseStart, span.start})
		}
		textCommandRefusals(check[proseStart:span.start], proseStart, findings)
		proseStart = span.end
	}
	switch {
	case notice:
	case runtime:
		metadata = []sourceSpan{{0, len(data)}}
		if isShellSource(name, data) {
			shellCommandRefusals(data, check, true, true, findings)
			proseStart = len(data)
		} else if path.Ext(name) == ".py" {
			// Before the first Python statement, a standalone # line
			// cannot be part of a string or a continued expression.
			offset := 0
			for raw := range bytes.SplitSeq(check, []byte("\n")) {
				line := bytes.TrimSuffix(raw, []byte("\r"))
				content := bytes.TrimLeft(line, " \t")
				if bytes.ContainsRune(line, '\r') || len(content) != 0 && content[0] != '#' {
					break
				}
				for _, match := range publicRepositoryURLs.FindAllIndex(line, -1) {
					if bytes.HasSuffix(line[match[0]:match[1]], []byte(retiredManifestSuffix)) {
						mask(check[offset+match[0] : offset+match[1]])
					}
				}
				offset += len(raw) + 1
			}
		}
	default:
		translate := rootPackage && !strings.EqualFold(path.Base(name), "CHANGELOG.md") && utf8.Valid(data)
		var installFence func(sourceSpan)
		if selfInstall.before != "" && translate && standaloneCR(data) < 0 {
			installFence = func(span sourceSpan) {
				if string(data[span.start:span.end]) == selfInstall.before {
					edits = append(edits, instructionEdit{span, selfInstall.after})
				}
			}
		}
		scanMarkdown(data, func(span markdownInline, logical shellSource, runnable bool) {
			if !runnable {
				return
			}
			checkBefore(span.sourceSpan)
			local := make(map[int]string)
			shellSource{data: logical.data}.scan(true, discoverOnly, func(at int, reason string) { local[at] = reason })
			textCommandRefusals(logical.data, 0, local)
			for at, reason := range local {
				findings[logical.offset(at)] = reason
			}
			allowURLs(span.sourceSpan)
		}, func(span sourceSpan) { metadata = append(metadata, span) }, func(span sourceSpan) {
			if !translate {
				return
			}
			switch string(data[span.start:span.end]) {
			case "tessl plugin lint", "tessl plugin lint .":
				edits = append(edits, instructionEdit{span, "acr validate ."})
			}
		}, func(span shellSpan, body shellSource) {
			checkBefore(span.sourceSpan)
			local := make(map[int]string)
			checked := bytes.Clone(body.data)
			shellCommandRefusals(body.data, checked, span.complete, false, local)
			literalStateRefusals(checked, []sourceSpan{{0, len(checked)}}, local)
			for at, reason := range local {
				findings[body.offset(at)] = reason
			}
			// Carry a proof into the independent raw checks only for the
			// contributing bytes it actually masked in the copyable body.
			for i, b := range checked {
				if b != body.data[i] {
					check[body.offset(i)] = b
				}
			}
		}, installFence)
	}
	checkBefore(sourceSpan{len(data), len(data)})
	for _, edit := range edits {
		delete(findings, edit.span.start) // exactly one confirmed invocation
	}
	literalStateRefusals(check, metadata, findings)
	if reason := formatRefusals(data, findings); reason != "" {
		problem := &sourceProblem{reason: reason}
		for start := range findings {
			// Keep the actual occurrence for comparing reviewed and original
			// text. Stop before surrounding prose or a shell command separator.
			end := start
			for end < len(data) && !bytes.ContainsRune([]byte("\r\n`\"';&|<>"), rune(data[end])) {
				end++
			}
			end = start + len(bytes.TrimRight(data[start:end], " \t"))
			problem.spans = append(problem.spans, sourceSpan{start, max(start+1, end)})
		}
		slices.SortFunc(problem.spans, func(a, b sourceSpan) int { return a.start - b.start })
		var reasons []string
		for _, span := range problem.spans {
			if reason := findings[span.start]; !slices.Contains(reasons, reason) {
				reasons = append(reasons, reason)
			}
		}
		problem.unlocatedReason = strings.Join(reasons, "; ")
		return data, problem
	}
	if len(edits) == 0 {
		return data, nil
	}
	var next bytes.Buffer
	last := 0
	slices.SortFunc(edits, func(a, b instructionEdit) int { return a.span.start - b.span.start })
	for _, edit := range edits {
		next.Write(data[last:edit.span.start])
		next.WriteString(edit.text)
		last = edit.span.end
	}
	next.Write(data[last:])
	return next.Bytes(), nil
}

// A provenance URL can cover an occurrence also found by the inline shell
// decoder. A prefix of a decoded dependency is insufficient: match the
// evidence itself on the original URL before discharging it.
func allowLiteralURL(raw []byte, start int, findings map[int]string) {
	offsets := make([]int, len(raw))
	for i := range offsets {
		offsets[i] = start + i
	}
	clear := func(at int, reason string) {
		if findings[at] == reason {
			delete(findings, at)
		}
	}
	word := shellWordValue{value: string(raw), offsets: offsets}
	word.stateEvidence(clear)
	for _, e := range shellWordEvidence(word.value, offsets) {
		clear(e.at, literalShellReason(e.reason))
	}
}
