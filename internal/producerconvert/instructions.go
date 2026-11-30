package producerconvert

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"io/fs"
	"path"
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
	for _, match := range publicRepositoryURLs.FindAllIndex(check, -1) {
		mask(check[match[0]:match[1]])
	}
	mask(check[include.start:include.end])
	runtime := state.Mode&0o111 != 0 || semanticScope(name) != "instructions"
	shell := runtime && !notice && (path.Ext(name) == ".sh" || bytes.HasPrefix(data, []byte("#!/bin/sh\n")) || bytes.HasPrefix(data, []byte("#!/bin/sh\r\n")))
	if shell {
		offset := 0
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			if bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("#")) {
				mask(check[offset : offset+len(line)])
			} else if len(bytes.TrimSpace(line)) != 0 {
				break // Later shell lines may be quoted or inside a heredoc.
			}
			offset += len(line) + 1
		}
	}
	var metadata, edits []sourceSpan
	switch {
	case notice:
	case runtime:
		metadata = []sourceSpan{{0, len(data)}}
	default:
		translate := rootPackage && !strings.EqualFold(path.Base(name), "CHANGELOG.md") && utf8.Valid(data)
		scanMarkdown(data, func(span sourceSpan) { metadata = append(metadata, span) }, func(span sourceSpan) {
			if !translate {
				return
			}
			switch string(data[span.start:span.end]) {
			case "tessl plugin lint", "tessl plugin lint .":
				edits = append(edits, span)
				mask(check[span.start:span.end])
			}
		})
	}
	if reason := semanticRefusal(check, metadata, shell); reason != "" {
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
