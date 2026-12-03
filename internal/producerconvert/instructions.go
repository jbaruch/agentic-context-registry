package producerconvert

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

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

func inspectInstructions(name string, state fileState, notice, rootPackage, checkoutIgnore bool, include sourceSpan) ([]byte, *sourceProblem) {
	data := state.Content
	if checkoutIgnore {
		return data, nil // Git interprets this file as comments and ignore patterns.
	}
	check := bytes.Clone(data)
	runtime := state.Mode&0o111 != 0 || semanticScope(name) != "instructions"
	mask(check[include.start:include.end])
	findings := make(map[int]string)
	var metadata, edits []sourceSpan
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
				edits = append(edits, span)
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
		})
	}
	checkBefore(sourceSpan{len(data), len(data)})
	for _, edit := range edits {
		delete(findings, edit.start) // exactly one confirmed lint invocation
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
	for _, edit := range edits {
		next.Write(data[last:edit.start])
		next.WriteString("acr validate .")
		last = edit.end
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

// Only an entirely stable include array can be masked in the raw scan. Check
// unstable entries in decoded form first, and locate refusals on the JSON values.
func checkPyrightInclude(data []byte, selected string, retained tree, roots []string) (sourceSpan, *sourceProblem) {
	var config map[string]jsontext.Value
	if json.Unmarshal(data, &config) != nil {
		return sourceSpan{}, nil // Invalid JSON still goes through the raw scan.
	}
	include := config["include"]
	if len(include) == 0 || include[0] != '[' || bytes.Count(data, include) != 1 {
		return sourceSpan{}, nil
	}
	start := bytes.Index(data, include)
	decoder := jsontext.NewDecoder(bytes.NewReader(include))
	if _, err := decoder.ReadToken(); err != nil {
		return sourceSpan{}, nil
	}
	stable := true
	var problem *sourceProblem
	for decoder.PeekKind() != ']' {
		raw, err := decoder.ReadValue()
		if err != nil {
			return sourceSpan{}, problem
		}
		var entry string
		if json.Unmarshal(raw, &entry) != nil {
			stable = false
			continue
		}
		entry = strings.TrimPrefix(entry, "./")
		state, exists := retained[path.Join(selected, entry)]
		first, _, _ := strings.Cut(entry, "/")
		if exists && state.Link == "" && fs.ValidPath(entry) && !strings.ContainsAny(entry, `*?[\`) && first != ".tessl" && first != ".tessl-plugin" {
			continue
		}
		stable = false
		// Even a mapped native mount is not a checkout-relative include path.
		_, err = packageref.RewriteFiles([]byte(entry), nil, roots)
		var ref *packageref.ReferenceError
		if errors.As(err, &ref) {
			end := start + int(decoder.InputOffset())
			span := sourceSpan{end - len(raw), end}
			if problem == nil {
				problem = &sourceProblem{reason: "owned reference " + ref.Reason, spans: []sourceSpan{span}}
			} else {
				problem.laterSpans = append(problem.laterSpans, span)
			}
		}
	}
	if !stable {
		return sourceSpan{}, problem
	}
	return sourceSpan{start, start + len(include)}, nil
}
