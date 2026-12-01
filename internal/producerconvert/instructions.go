package producerconvert

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"io/fs"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// Mask only for checking. Preserve newlines and byte offsets for refusals.
func mask(data []byte) {
	for i, b := range data {
		if b != '\n' && b != '\r' {
			data[i] = ' '
		}
	}
}

func producerInstructions(name string, state fileState, notice, rootPackage, checkoutIgnore bool, include sourceSpan) ([]byte, string) {
	data := state.Content
	if checkoutIgnore {
		return data, "" // Git interprets this file as comments and ignore patterns.
	}
	check := bytes.Clone(data)
	runtime := state.Mode&0o111 != 0 || semanticScope(name) != "instructions"
	mask(check[include.start:include.end])
	findings := make(map[int]string)
	var metadata, edits []sourceSpan
	var shells []shellSpan
	inspectShell := func(span shellSpan, visible shellSource) {
		shells = append(shells, span)
		shellCommandRefusals(data, check, span, findings)
		if len(visible.data) != 0 {
			// An exemption on the physical lines cannot clear an operation
			// found only after Markdown removed the container indentation.
			extra := make(map[int]string)
			checked := bytes.Clone(visible.data)
			body := sourceSpan{0, len(checked)}
			shellCommandRefusals(visible.data, checked, shellSpan{body, span.complete}, extra)
			literalStateRefusals(checked, []sourceSpan{body}, extra)
			for at, reason := range extra {
				findings[visible.offset(at)] = reason
			}
		}
	}
	switch {
	case notice:
	case runtime:
		metadata = []sourceSpan{{0, len(data)}}
		firstLine, _, terminated := bytes.Cut(data, []byte("\n"))
		header := string(bytes.TrimSuffix(firstLine, []byte("\r")))
		shell := path.Ext(name) == ".sh" || terminated &&
			(header == "#!/bin/sh" || header == "#!/bin/bash" || header == "#!/usr/bin/env bash")
		if shell {
			inspectShell(shellSpan{sourceSpan{0, len(data)}, true}, shellSource{})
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
		scanMarkdown(data, func(_ markdownInline, logical shellSource, runnable bool) {
			if runnable {
				logical.scan(true, discoverOnly, func(at int, reason string) { findings[at] = reason })
			}
		}, func(span sourceSpan) { metadata = append(metadata, span) }, func(span sourceSpan) {
			if !translate {
				return
			}
			switch string(data[span.start:span.end]) {
			case "tessl plugin lint", "tessl plugin lint .":
				edits = append(edits, span)
				mask(check[span.start:span.end])
			}
		}, inspectShell)
	}
	if notice || !runtime {
		for _, match := range publicRepositoryURLs.FindAllIndex(check, -1) {
			if !slices.ContainsFunc(shells, func(s shellSpan) bool { return match[0] < s.end && match[1] > s.start }) {
				if len(findings) != 0 {
					allowLiteralURL(data[match[0]:match[1]], match[0], findings)
				}
				mask(check[match[0]:match[1]])
			}
		}
	}
	for _, edit := range edits {
		delete(findings, edit.start) // exactly one confirmed lint invocation
	}
	if reason := semanticRefusal(check, metadata, shells, findings); reason != "" {
		return data, reason
	}
	if len(edits) == 0 {
		return data, ""
	}
	var next bytes.Buffer
	last := 0
	for _, edit := range edits {
		next.Write(data[last:edit.start])
		next.WriteString("acr validate .")
		last = edit.end
	}
	next.Write(data[last:])
	return next.Bytes(), ""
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

// A uniquely located, decoded include array whose entries are existing
// checkout paths is data, not an invocation or a native installation mount.
func stablePyrightInclude(data []byte, selected string, retained tree) sourceSpan {
	var config map[string]jsontext.Value
	if json.Unmarshal(data, &config) != nil {
		return sourceSpan{}
	}
	include := config["include"]
	if len(include) == 0 || include[0] != '[' || bytes.Count(data, include) != 1 {
		return sourceSpan{}
	}
	var entries []string
	if json.Unmarshal(include, &entries) != nil {
		return sourceSpan{}
	}
	for _, entry := range entries {
		entry = strings.TrimPrefix(entry, "./")
		state, exists := retained[path.Join(selected, entry)]
		first, _, _ := strings.Cut(entry, "/")
		if !exists || state.Link != "" || !fs.ValidPath(entry) || strings.ContainsAny(entry, `*?[\`) || first == ".tessl" || first == ".tessl-plugin" {
			return sourceSpan{}
		}
	}
	start := bytes.Index(data, include)
	return sourceSpan{start, start + len(include)}
}
