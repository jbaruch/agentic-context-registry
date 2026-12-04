package producerconvert

import (
	"bytes"
	"regexp"
	"slices"
)

// Match a complete record with a simple literal Tessl command or path, not
// a past-tense fragment inside prose. Only flagged references get archived.
const historicalLiteral = "`(tessl(?: [A-Za-z0-9_./-]+)+|[A-Za-z0-9_./-]+)`"

var historicalRecord = regexp.MustCompile(`^(?:[-+*] )?(?:Used ` + historicalLiteral + ` in that release\.|An old release used ` + historicalLiteral + `\.)[ \t]*(?:\r?\n)?$`)

type reviewedChangelogArchive struct {
	wrapper, payload, fence sourceSpan
}

// A stamp and a historical-looking sentence don't establish how other prose
// relates to the sentence. Require a release body made entirely of recognized
// records. Check source gaps too, since Markdown can omit some input from its
// block tree. Only validated, digest-bound reviewed wrappers count as records.
func (s changelogSection) hasArchivalContext(reviewed []reviewedChangelogArchive) bool {
	spans := s.records
	if len(reviewed) != 0 {
		spans = slices.Clone(spans)
		for _, archive := range reviewed {
			spans = append(spans, archive.wrapper)
		}
		slices.SortFunc(spans, func(a, b sourceSpan) int { return a.start - b.start })
	}
	cursor := s.heading().end
	for _, span := range spans {
		if cursor > span.start || len(bytes.Trim(s.body[cursor-s.start:span.start-s.start], " \t\r\n")) != 0 {
			return false
		}
		cursor = span.end
	}
	return len(bytes.Trim(s.body[cursor-s.start:], " \t\r\n")) == 0
}

type automaticArchive struct {
	span, heading sourceSpan
	originalLine  int
}

func (c changelogConversion) historicalRecords(data []byte, reviewed []reviewedChangelogArchive) []automaticArchive {
	var records []automaticArchive
	line, last := 1, 0
	for _, section := range changelogSections(data, c.version) {
		// Validated reviewed wrappers are in source order and within a section.
		end := 0
		for end < len(reviewed) && reviewed[end].wrapper.end <= section.start+len(section.body) {
			end++
		}
		archives := reviewed[:end]
		reviewed = reviewed[end:]
		if len(section.records) == 0 || !section.hasArchivalContext(archives) {
			continue
		}
		problem := c.inspectRelease(section.body, section.start)
		findings := make(map[int]int)
		for _, spans := range [][]sourceSpan{problem.spans, problem.laterSpans} {
			for _, span := range spans {
				findings[span.start] = max(findings[span.start], span.end)
			}
		}
		for _, span := range section.records {
			heading := section.heading()
			match := historicalRecord.FindSubmatchIndex(data[span.start:span.end])
			start, end := match[2], match[3]
			if start < 0 {
				start, end = match[4], match[5]
			}
			start, end = span.start+start, span.start+end
			literal := data[start:end]
			found := findings[start]
			command := found > start && found <= end && bytes.HasPrefix(literal, []byte("tessl "))
			mount := found == end && bytes.HasPrefix(literal, []byte(c.installed))
			if command || mount {
				line += bytes.Count(data[last:span.start], []byte{'\n'})
				last = span.start
				records = append(records, automaticArchive{span, heading, line})
			}
		}
	}
	return records
}

func (c changelogConversion) automaticArchives(original []byte, reviewed reviewedFile, archives []reviewedChangelogArchive) []automaticArchive {
	if standaloneCR(original) >= 0 || standaloneCR(reviewed.content) >= 0 {
		return nil // The Markdown parser and source offsets must agree on physical lines.
	}
	records := c.historicalRecords(original, nil)
	if len(records) == 0 || len(reviewed.origins) == 0 {
		return records
	}
	// Reparse after reviewed edits. They can invalidate an original candidate,
	// but cannot make a newly formed record or release eligible.
	remaining := make(map[sourceSpan]sourceSpan)
	for _, record := range c.historicalRecords(reviewed.content, archives) {
		remaining[record.span] = record.heading
	}
	var result []automaticArchive
	for _, record := range records {
		span, untouched := untouchedChangelogSpan(record.span, reviewed.origins)
		heading, sameRelease := untouchedChangelogSpan(record.heading, reviewed.origins)
		if untouched && sameRelease && remaining[span] == heading {
			result = append(result, automaticArchive{span, heading, record.originalLine})
		}
	}
	return result
}

func untouchedChangelogSpan(span sourceSpan, edits []replacementOrigin) (sourceSpan, bool) {
	delta := 0
	for _, edit := range edits {
		if edit.before.start >= span.end {
			break
		}
		if span.start < edit.before.end {
			return sourceSpan{}, false
		}
		delta = edit.after.end - edit.before.end
	}
	return sourceSpan{span.start + delta, span.end + delta}, true
}

type renderedChangelogArchive struct {
	heading int
	wrapper sourceSpan
	fence   sourceSpan
}

func writeChangelogRelease(out *bytes.Buffer, section changelogSection, records []automaticArchive, rendered []renderedChangelogArchive, reviewed []reviewedChangelogArchive, renderedReviewed *[]renderedChangelogArchive) ([]renderedChangelogArchive, []automaticArchive) {
	base, cursor := out.Len(), 0
	copyThrough := func(end int) {
		// Project exact reviewed spans through the bytes being copied, never
		// by searching for an archive label or matching another excerpt.
		delta := out.Len() - (section.start + cursor)
		for len(reviewed) != 0 && reviewed[0].wrapper.end <= section.start+end {
			archive := reviewed[0]
			reviewed = reviewed[1:]
			if archive.wrapper.start >= section.start+cursor {
				shift := func(span sourceSpan) sourceSpan {
					return sourceSpan{span.start + delta, span.end + delta}
				}
				*renderedReviewed = append(*renderedReviewed, renderedChangelogArchive{base, shift(archive.wrapper), shift(archive.fence)})
			}
		}
		out.Write(section.body[cursor:end])
	}
	eol := "\n"
	if bytes.HasSuffix(section.body[:section.heading().end-section.start], []byte("\r\n")) {
		eol = "\r\n"
	}
	for len(records) != 0 && records[0].heading.start == section.start {
		start, end := records[0].span.start-section.start, records[0].span.end-section.start
		copyThrough(start)
		wrapper := out.Len()
		out.WriteString(eol + archiveLabel + eol + eol)
		open := out.Len()
		out.WriteString("~~~text" + eol)
		out.Write(section.body[start:end])
		// Always add exactly one separator, including for terminated records.
		// Stripping that separator recovers the saved bytes without the source.
		out.WriteString(eol)
		close := out.Len()
		out.WriteString("~~~" + eol + eol)
		rendered = append(rendered, renderedChangelogArchive{base, sourceSpan{wrapper, out.Len()}, sourceSpan{open, close}})
		cursor, records = end, records[1:]
	}
	copyThrough(len(section.body))
	return rendered, records
}

func visibleChangelogArchives(data []byte, version string, rendered []renderedChangelogArchive) bool {
	if len(rendered) == 0 {
		return true
	}
	for _, section := range changelogSections(data, version) {
		for len(rendered) != 0 && rendered[0].heading == section.start {
			archive := rendered[0]
			if !section.containsRecord(archive.wrapper) || !slices.Contains(section.fences, archive.fence) {
				return false
			}
			rendered = rendered[1:]
		}
	}
	return len(rendered) == 0
}
