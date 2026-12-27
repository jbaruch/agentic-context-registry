package preserve

import (
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"

	"bytes"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

var bareTOMLKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type tomlSection struct {
	path        []string
	insertAt    int
	headerStart int
	headerEnd   int
}

type tomlField struct {
	location     *configLocation
	value        *unstable.Node
	array        *tomlArray
	inlineArrays []*tomlArray
}

type tomlArray struct {
	container  []string
	openStart  int
	closeStart int
	members    []*tomlArrayMember
}

type tomlArrayMember struct {
	location    *configLocation
	start       int
	end         int
	commaBefore int
	commaAfter  int
	parent      *tomlArray
	index       int
}

type tomlNativeHookGroup struct {
	continuation string // descendant table outside the removable span
	location     *configLocation
	start        int
	end          int
}

type tomlUnmanagedFragment struct {
	offset int
	raw    []byte
}

type tomlDocument struct {
	path             string
	content          []byte
	entries          []*configLocation
	fields           []*tomlField
	arrays           map[string]*tomlArray
	sections         map[string]*tomlSection
	dottedContainers map[string]bool
	comments         []tomlUnmanagedFragment
	nativeHookGroups []*tomlNativeHookGroup
	eol              []byte
	missing          bool
}

// scanNativeTOMLHookGroups locates every [[hooks.E]] block (plus its nested
// [[hooks.E.hooks]] sub-tables and their key/value pairs) using the TOML parser
// to obtain exact byte offsets. This replaces the former line-based heuristic
// that mistook multiline-array continuation lines starting with '[' for
// table headers, causing spurious fail-closed conflicts.
func scanNativeTOMLHookGroups(documentPath string, content []byte) ([]*tomlNativeHookGroup, error) {
	var groups []*tomlNativeHookGroup
	latest := make(map[string]*tomlNativeHookGroup)
	var current *tomlNativeHookGroup

	finish := func() {
		if current == nil {
			return
		}
		current.location.raw = append([]byte(nil), content[current.start:current.end]...)
		current.location.valueStart = current.start
		current.location.valueEnd = current.end
		current.location.removeStart = current.start
		current.location.removeEnd = current.end
		current.location.formatData = current
		groups = append(groups, current)
		current = nil
	}

	parser := unstable.Parser{KeepComments: true}
	parser.Reset(content)
	for parser.NextExpression() {
		expression := parser.Expression()
		switch expression.Kind {
		case unstable.Comment:
			// Comments neither extend nor terminate a native hook group.
		case unstable.Table, unstable.ArrayTable:
			path := tomlNodeKey(expression)
			// Neither inline event arrays nor nested array tables under
			// [[hooks]] have the ledger address hooks.<event>.
			if expression.Kind == unstable.ArrayTable && len(path) == 1 && path[0] == "hooks" {
				return nil, conflict(CodeConfigConflict, documentPath, "hooks is an array of tables, restore the [hooks] table before retrying")
			}
			if expression.Kind == unstable.ArrayTable && len(path) == 2 && path[0] == "hooks" {
				// [[hooks.E]] — start a new native hook group.  The span is
				// initialized to the header line so a bare [[hooks.E]] entry
				// (no nested sub-table) is still accepted, matching the former
				// line-based scanner's behaviour.
				finish()
				start := tomlLineStart(content, firstTOMLKeyOffset(expression))
				current = &tomlNativeHookGroup{start: start, end: tomlLineEnd(content, start)}
				latest[path[1]] = current
				current.location = &configLocation{
					container: []string{"hooks", path[1]},
					kind:      adapter.ConfigElement,
				}
			} else if expression.Kind == unstable.ArrayTable && current != nil && len(path) == 3 && path[0] == "hooks" && path[1] == current.location.container[1] && path[2] == "hooks" {
				// [[hooks.E.hooks]] — nested sub-table still belongs to the current group.
				// ArrayTable nodes carry no Raw span of their own (see lastTOMLKeyEnd);
				// use tomlHeaderTokenEnd (the existing header-token-span convention) so
				// that a trailing operator comment on the last empty handler header stays
				// outside the group span and is preserved on removal.  Key/value pairs
				// that follow extend current.end via the KeyValue case below, so this
				// only takes effect when the handler has no body.
				current.end = tomlHeaderTokenEnd(content, lastTOMLKeyEnd(expression), true)
			} else {
				// TOML can attach a descendant to an earlier array element even
				// after unrelated tables. Its contiguous span is only a prefix.
				if len(path) > 2 && path[0] == "hooks" {
					if group := latest[path[1]]; group != nil {
						group.continuation = strings.Join(path, ".")
					}
				}
				finish()
			}
		case unstable.KeyValue:
			// Key/value pairs inside the current group extend its span.
			if current != nil {
				exprEnd := int(expression.Raw.Offset + expression.Raw.Length)
				current.end = tomlLineEnd(content, exprEnd)
			}
		default:
			// Unknown expression kinds defensively end the current group.
			if current != nil {
				finish()
			}
		}
	}
	if err := parser.Error(); err != nil {
		return nil, conflict(CodeConfigConflict, documentPath, fmt.Sprintf("invalid TOML: %v", err))
	}
	finish()
	return groups, nil
}

func (location *configLocation) tableContinuation() string {
	if group, ok := location.formatData.(*tomlNativeHookGroup); ok {
		return group.continuation
	}
	return ""
}

func isNativeTOMLHookEntry(entry adapter.ConfigEntry) bool {
	return entry.Representation == adapter.ConfigEntryTOMLHookTables
}

type nativeTOMLHookValue struct {
	Matcher string `toml:"matcher"`
	Hooks   []struct {
		Type           string `toml:"type"`
		Command        string `toml:"command"`
		CommandWindows string `toml:"command_windows"`
		Timeout        int    `toml:"timeout,omitempty"`
	} `toml:"hooks"`
}

func renderNativeTOMLHookEntry(entry adapter.ConfigEntry, eol []byte) ([]byte, error) {
	if !isNativeTOMLHookEntry(entry) {
		return nil, fmt.Errorf("entry %q is not a native hook array-table element", entry.Key)
	}
	if entry.Kind != adapter.ConfigElement || len(entry.Container) != 2 || entry.Container[0] != "hooks" {
		return nil, fmt.Errorf("native hook value %q must declare a hooks event container", entry.Key)
	}
	var wrapper struct {
		Value nativeTOMLHookValue `toml:"value"`
	}
	encoded := append([]byte("value = "), entry.EncodedValue...)
	decoder := toml.NewDecoder(bytes.NewReader(encoded)).DisallowUnknownFields()
	if err := decoder.Decode(&wrapper); err != nil {
		return nil, fmt.Errorf("decode native hook value %q: %w", entry.Key, err)
	}
	if len(wrapper.Value.Hooks) != 1 || wrapper.Value.Hooks[0].Type != "command" || wrapper.Value.Hooks[0].Command == "" {
		return nil, fmt.Errorf("native hook value %q must contain one command handler", entry.Key)
	}
	return wrapper.Value.render(entry.Container, eol), nil
}

func (value nativeTOMLHookValue) render(container []string, eol []byte) []byte {
	handler := value.Hooks[0]
	var out bytes.Buffer
	out.WriteString("[[")
	out.WriteString(encodeTOMLPath(container))
	out.WriteString("]]")
	out.Write(eol)
	if value.Matcher != "" {
		out.WriteString("matcher = ")
		out.WriteString(strconv.Quote(value.Matcher))
		out.Write(eol)
	}
	out.WriteString("[[")
	out.WriteString(encodeTOMLPath(append(append([]string(nil), container...), "hooks")))
	out.WriteString("]]")
	out.Write(eol)
	out.WriteString("type = \"command\"")
	out.Write(eol)
	if handler.Timeout != 0 {
		out.WriteString("timeout = ")
		out.WriteString(strconv.Itoa(handler.Timeout))
		out.Write(eol)
	}
	out.WriteString("command = ")
	out.WriteString(strconv.Quote(handler.Command))
	out.Write(eol)
	if handler.CommandWindows != "" {
		out.WriteString("command_windows = ")
		out.WriteString(strconv.Quote(handler.CommandWindows))
		out.Write(eol)
	}
	return out.Bytes()
}

// A foreign writer can change field order, indentation, string quoting, or
// array-table syntax. Recover the bytes the ledger hashes only if rendering
// the observed group preserves every decoded key, type and value.
func canonicalTOMLHook(location *configLocation) []byte {
	if location.kind != adapter.ConfigElement || len(location.container) != 2 || location.container[0] != "hooks" {
		return nil
	}
	raw := tomlEntryDocument(location)
	var hooks struct {
		Hooks map[string][]nativeTOMLHookValue `toml:"hooks"`
	}
	if toml.Unmarshal(raw, &hooks) != nil {
		return nil
	}
	groups := hooks.Hooks[location.container[1]]
	if len(groups) != 1 || len(groups[0].Hooks) != 1 {
		return nil
	}
	rendered := groups[0].render(location.container, []byte("\n"))
	var before, after map[string]any
	if toml.Unmarshal(raw, &before) != nil || toml.Unmarshal(rendered, &after) != nil || !reflect.DeepEqual(before, after) || hasTOMLComment(raw) {
		return nil
	}
	return rendered
}

// Wrap an inline hook in its event array so either spelling decodes as a group.
func tomlEntryDocument(location *configLocation) []byte {
	if _, native := location.formatData.(*tomlNativeHookGroup); native {
		return location.raw
	}
	if len(location.container) == 0 {
		return append([]byte("value = "), location.raw...)
	}
	return []byte(encodeTOMLPath(location.container) + " = [" + string(location.raw) + "]")
}

// Comments inside a group have no counterpart in the ledger's rendering.
// Exclude them from ownership, including comments inside an inline array.
func hasTOMLComment(raw []byte) bool {
	if !bytes.ContainsRune(raw, '#') {
		return false
	}
	parser := unstable.Parser{KeepComments: true}
	parser.Reset(raw)
	for parser.NextExpression() {
		if nodeHasComment(parser.Expression()) {
			return true
		}
	}
	return false
}

func nodeHasComment(node *unstable.Node) bool {
	for ; node != nil; node = node.Next() {
		if node.Kind == unstable.Comment || nodeHasComment(node.Child()) {
			return true
		}
	}
	return false
}

func parseTOMLDocument(path string, content []byte, missing bool) (*tomlDocument, error) {
	document := &tomlDocument{
		path: path, content: append([]byte(nil), content...), arrays: make(map[string]*tomlArray),
		sections: make(map[string]*tomlSection), dottedContainers: make(map[string]bool),
		eol: firstEOL(content), missing: missing,
	}
	if missing {
		return document, nil
	}
	if len(content) == 0 {
		return nil, conflict(CodeOwnershipConflict, path, "existing zero-byte target cannot provide a preservation proof")
	}
	nativeGroups, err := scanNativeTOMLHookGroups(path, content)
	if err != nil {
		return nil, err
	}
	document.nativeHookGroups = nativeGroups
	document.sections[tomlPathKey(nil)] = &tomlSection{insertAt: len(content), headerStart: -1, headerEnd: -1}
	parser := unstable.Parser{KeepComments: true}
	parserContent := maskNativeTOMLGroups(content, nativeGroups)
	parser.Reset(parserContent)
	currentTable := []string(nil)
	// Duplicate detection keys every path by its identity: each array-of-tables
	// element gets its own index segment, so a repeated [[t]] starts fresh keys
	// while a key repeated inside one element is still refused. The native hook
	// groups are masked to whitespace above, so the parser never sees them.
	identities := newTOMLIdentities()
	currentIdentity := []string(nil)
	seenKeys := make(map[string]bool)
	seenTables := make(map[string]bool)
	var currentSection *tomlSection = document.sections[tomlPathKey(nil)]
	for parser.NextExpression() {
		expression := parser.Expression()
		switch expression.Kind {
		case unstable.Comment:
			document.comments = append(document.comments, tomlUnmanagedFragment{
				offset: int(expression.Raw.Offset), raw: append([]byte(nil), parser.Raw(expression.Raw)...),
			})
		case unstable.Table, unstable.ArrayTable:
			tablePath := tomlNodeKey(expression)
			key := tomlPathKey(tablePath)
			identity, ok := identities.header(tablePath, expression.Kind == unstable.ArrayTable, seenTables)
			identityKey := tomlPathKey(identity)
			if !ok || seenTables[identityKey] || tomlPathOrPrefixSeen(identity, seenKeys) {
				return nil, conflict(CodeDuplicateConfigEntry, path, fmt.Sprintf("TOML table %q is defined more than once", strings.Join(tablePath, ".")))
			}
			seenTables[identityKey] = true
			currentIdentity = identity
			headerStart := tomlLineStart(content, firstTOMLKeyOffset(expression))
			currentSection.insertAt = headerStart
			currentTable = tablePath
			currentSection = &tomlSection{
				path: append([]string(nil), tablePath...), insertAt: len(content),
				headerStart: headerStart,
				headerEnd:   tomlHeaderTokenEnd(content, lastTOMLKeyEnd(expression), expression.Kind == unstable.ArrayTable),
			}
			document.sections[key] = currentSection
		case unstable.KeyValue:
			keyParts := tomlNodeKey(expression)
			for prefixLength := 1; prefixLength < len(keyParts); prefixLength++ {
				dotted := append(append([]string(nil), currentTable...), keyParts[:prefixLength]...)
				document.dottedContainers[tomlPathKey(dotted)] = true
			}
			fullPath := append(append([]string(nil), currentTable...), keyParts...)
			fullIdentity := append(append([]string(nil), currentIdentity...), tomlIdentityKeys(keyParts)...)
			fullIdentityKey := tomlPathKey(fullIdentity)
			if seenKeys[fullIdentityKey] || seenTables[fullIdentityKey] || identities.isArray(fullIdentity) ||
				tomlStrictPrefixSeen(fullIdentity, seenKeys) {
				return nil, conflict(CodeDuplicateConfigEntry, path, fmt.Sprintf("TOML key %q is defined more than once", strings.Join(fullPath, ".")))
			}
			seenKeys[fullIdentityKey] = true
			value := expression.Value()
			valueStart, err := tomlAssignmentValueStart(content, expression)
			if err != nil {
				return nil, conflict(CodeConfigConflict, path, err.Error())
			}
			valueEnd := int(expression.Raw.Offset + expression.Raw.Length)
			location := &configLocation{
				container: append([]string(nil), fullPath[:len(fullPath)-1]...), kind: adapter.ConfigField,
				key: fullPath[len(fullPath)-1], raw: append([]byte(nil), content[valueStart:valueEnd]...),
				valueStart: valueStart, valueEnd: valueEnd,
				removeStart: int(expression.Raw.Offset), removeEnd: valueEnd,
			}
			field := &tomlField{location: location, value: value}
			location.formatData = field
			document.entries = append(document.entries, location)
			document.fields = append(document.fields, field)
			if value.Kind == unstable.Array {
				field.array = document.indexTOMLArray(&parser, fullPath, valueStart, valueEnd, value)
			} else if value.Kind == unstable.InlineTable && len(fullPath) == 1 && fullPath[0] == "hooks" {
				children := value.Children()
				for children.Next() {
					child := children.Node()
					if child.Kind != unstable.KeyValue || child.Value().Kind != unstable.Array {
						continue
					}
					event := tomlNodeKey(child)
					if len(event) != 1 {
						continue
					}
					start, err := tomlAssignmentValueStart(content, child)
					if err != nil {
						return nil, conflict(CodeConfigConflict, path, err.Error())
					}
					end := int(child.Raw.Offset + child.Raw.Length)
					array := document.indexTOMLArray(&parser, []string{"hooks", event[0]}, start, end, child.Value())
					field.inlineArrays = append(field.inlineArrays, array)
				}
			}
			if err := checkTOMLInlineDuplicates(&parser, value, nil, path); err != nil {
				return nil, err
			}
		}
	}
	if err := parser.Error(); err != nil {
		return nil, conflict(CodeConfigConflict, path, fmt.Sprintf("invalid TOML: %v", err))
	}
	for _, group := range nativeGroups {
		if tomlPathOrPrefixSeen(tomlIdentityKeys(group.location.container), seenKeys) {
			return nil, conflict(CodeDuplicateConfigEntry, path, fmt.Sprintf("TOML key %q also defines a hook group", strings.Join(group.location.container, ".")))
		}
		document.entries = append(document.entries, group.location)
	}
	return document, nil
}

func maskNativeTOMLGroups(content []byte, groups []*tomlNativeHookGroup) []byte {
	masked := append([]byte(nil), content...)
	for _, group := range groups {
		for index := group.start; index < group.end; index++ {
			if masked[index] != '\n' && masked[index] != '\r' {
				masked[index] = ' '
			}
		}
	}
	return masked
}

func (document *tomlDocument) locations() []*configLocation {
	return document.entries
}

// tableSpan returns the disjoint byte ranges covering one table's header token
// and every key/value assignment it declares, plus those field locations.
//
// The ranges are deliberately not one contiguous span. Positive evidence about
// an integration proves ownership of its header and its assignments, never of
// a comment somebody wrote around them, so a comment on the header line,
// between two fields, or trailing an assignment survives the removal. A line
// left holding nothing but whitespace is removed whole, and blank lines
// immediately after the last removed line are absorbed with it, so an ordinary
// comment-free table still leaves no residue.
func (document *tomlDocument) tableSpan(container []string) ([]configEdit, []*configLocation, bool) {
	section, known := document.sections[tomlPathKey(container)]
	if !known || section.headerStart < 0 {
		return nil, nil, false
	}
	var fields []*configLocation
	spans := []configEdit{{start: section.headerStart, end: section.headerEnd}}
	for _, location := range document.entries {
		if location.kind != adapter.ConfigField || !sameContainer(location.container, container) {
			continue
		}
		fields = append(fields, location)
		spans = append(spans, configEdit{start: location.removeStart, end: location.removeEnd})
	}
	// A multiline value carries its own comments inside the assignment's byte
	// range. Ownership of the canonical value proves nothing about them, so
	// their bytes are protected from the removal.
	var protected []configEdit
	for _, span := range spans {
		protected = append(protected, tomlCommentSpans(document.content, span.start, span.end)...)
	}
	return tidyTOMLRemovalSpans(document.content, spans, protected, section.insertAt), fields, true
}

// tomlCommentSpans returns the byte range of every comment inside [start,end),
// from its # to the end of its line.
//
// A # inside a string is not a comment, so the scan tracks basic and literal
// strings the way the document's other offset scanners do. The ranges this
// feeds are only ever subtracted from a removal, so a missed comment costs
// preservation, never correctness of the surviving document; the shapes it
// runs on are verified-canonical entries whose values are simple strings.
func tomlCommentSpans(content []byte, start, end int) []configEdit {
	if start < 0 {
		start = 0
	}
	if end > len(content) {
		end = len(content)
	}
	var spans []configEdit
	quote := byte(0)
	escaped := false
	for offset := start; offset < end; offset++ {
		character := content[offset]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if quote == '"' && character == '\\' {
				escaped = true
				continue
			}
			if character == quote {
				quote = 0
			}
			continue
		}
		switch character {
		case '\'', '"':
			quote = character
		case '#':
			commentEnd := offset
			for commentEnd < end && content[commentEnd] != '\n' {
				commentEnd++
			}
			for commentEnd > offset && content[commentEnd-1] == '\r' {
				commentEnd--
			}
			spans = append(spans, configEdit{start: offset, end: commentEnd})
			offset = commentEnd
		}
	}
	return spans
}

// tidyTOMLRemovalSpans widens each removal to the whitespace that belonged to
// the removed token and to whole lines that keep nothing but whitespace, then
// returns the maximal disjoint ranges. Bytes nobody proved ownership of — a
// comment, another table's content — are never covered: protected ranges are
// cleared from the removal before any widening, and no later pass can re-cover
// them because widening only ever absorbs spaces and tabs.
func tidyTOMLRemovalSpans(content []byte, spans, protected []configEdit, limit int) []configEdit {
	if len(spans) == 0 {
		return nil
	}
	removed := make([]bool, len(content))
	lineStarts := make(map[int]struct{}, len(spans))
	for _, span := range spans {
		for index := span.start; index < span.end && index < len(content); index++ {
			removed[index] = true
		}
		// Every line the span touches, not just the one it starts on: a
		// multiline value's interior lines would otherwise keep their own
		// terminators and leave blank residue behind.
		for lineStart := tomlLineStart(content, span.start); lineStart < span.end; lineStart = tomlLineEnd(content, lineStart) {
			lineStarts[lineStart] = struct{}{}
			if tomlLineEnd(content, lineStart) == lineStart {
				break
			}
		}
	}
	for _, span := range protected {
		for index := span.start; index < span.end && index < len(content); index++ {
			removed[index] = false
		}
		lineStarts[tomlLineStart(content, span.start)] = struct{}{}
	}
	lastRemovedLineEnd := 0
	for lineStart := range lineStarts {
		lineEnd := tomlLineEnd(content, lineStart)
		contentEnd := lineEnd
		for contentEnd > lineStart && (content[contentEnd-1] == '\n' || content[contentEnd-1] == '\r') {
			contentEnd--
		}
		blank := true
		for index := lineStart; index < contentEnd; index++ {
			if !removed[index] && content[index] != ' ' && content[index] != '\t' {
				blank = false
				break
			}
		}
		if blank {
			for index := lineStart; index < lineEnd; index++ {
				removed[index] = true
			}
			if lineEnd > lastRemovedLineEnd {
				lastRemovedLineEnd = lineEnd
			}
			continue
		}
		// The line survives, so its terminator must too: a removal that ran
		// through it would otherwise splice this line onto the next and merge
		// two comments into one.
		for index := contentEnd; index < lineEnd; index++ {
			removed[index] = false
		}
		absorbAdjacentTOMLSpaces(content, removed, lineStart, contentEnd)
	}
	for lastRemovedLineEnd != 0 && lastRemovedLineEnd < limit && isTOMLBlankLine(content, lastRemovedLineEnd) {
		next := tomlLineEnd(content, lastRemovedLineEnd)
		for index := lastRemovedLineEnd; index < next && index < limit; index++ {
			removed[index] = true
		}
		lastRemovedLineEnd = next
	}
	var edits []configEdit
	for index := 0; index < len(content); {
		if !removed[index] {
			index++
			continue
		}
		start := index
		for index < len(content) && removed[index] {
			index++
		}
		edits = append(edits, configEdit{start: start, end: index})
	}
	return edits
}

// absorbAdjacentTOMLSpaces extends each removed run on a surviving line over
// the spaces and tabs that only separated it from what remains.
func absorbAdjacentTOMLSpaces(content []byte, removed []bool, lineStart, contentEnd int) {
	for index := lineStart; index < contentEnd; index++ {
		if !removed[index] {
			continue
		}
		start := index
		for index < contentEnd && removed[index] {
			index++
		}
		for start > lineStart && (content[start-1] == ' ' || content[start-1] == '\t') {
			start--
			removed[start] = true
		}
		for index < contentEnd && (content[index] == ' ' || content[index] == '\t') {
			removed[index] = true
			index++
		}
	}
}

// tomlLineEnd returns the offset just past the line break that ends the line
// containing offset.
func tomlLineEnd(content []byte, offset int) int {
	if offset >= len(content) {
		return len(content)
	}
	newline := bytes.IndexByte(content[offset:], '\n')
	if newline < 0 {
		return len(content)
	}
	return offset + newline + 1
}

// isTOMLBlankLine reports whether the line starting at offset holds only
// whitespace.
func isTOMLBlankLine(content []byte, offset int) bool {
	if offset >= len(content) {
		return false
	}
	end := tomlLineEnd(content, offset)
	return len(bytes.TrimSpace(content[offset:end])) == 0
}

func (document *tomlDocument) validateDesired(entry adapter.ConfigEntry) error {
	prefix := []byte("acr_value = ")
	wrapper := append(append(append([]byte(nil), prefix...), entry.EncodedValue...), '\n')
	parser := unstable.Parser{}
	parser.Reset(wrapper)
	if !parser.NextExpression() || parser.Expression().Kind != unstable.KeyValue {
		if parser.Error() != nil {
			return fmt.Errorf("entry %q is not a valid TOML value: %v", entry.Key, parser.Error())
		}
		return fmt.Errorf("entry %q is not a valid TOML value", entry.Key)
	}
	expression := parser.Expression()
	valueStart, err := tomlAssignmentValueStart(wrapper, expression)
	if err != nil {
		return err
	}
	valueEnd := int(expression.Raw.Offset + expression.Raw.Length)
	if valueStart != len(prefix) || valueEnd != len(prefix)+len(entry.EncodedValue) || parser.NextExpression() || parser.Error() != nil {
		return fmt.Errorf("entry %q must contain exactly one TOML value without outer whitespace", entry.Key)
	}
	return nil
}

func (document *tomlDocument) written(entry adapter.ConfigEntry) ([]byte, error) {
	if isNativeTOMLHookEntry(entry) {
		return renderNativeTOMLHookEntry(entry, document.eol)
	}
	return entry.EncodedValue, nil
}

func (document *tomlDocument) apply(desired []adapter.ConfigEntry, previous map[string]*configLocation) ([]byte, map[string][]byte, error) {
	if document.missing {
		candidate, raw, err := renderNewTOML(desired, document.eol)
		if err != nil {
			return nil, nil, conflict(CodeConfigConflict, document.path, err.Error())
		}
		return candidate, raw, nil
	}
	desiredByOwner := make(map[string]adapter.ConfigEntry, len(desired))
	for _, entry := range desired {
		desiredByOwner[desiredOwnerKey(entry)] = entry
	}
	removedFields := make(map[*tomlField]bool)
	removedElements := make(map[*tomlArray]map[int]bool)
	removedNativeGroups := make(map[*tomlNativeHookGroup]bool)
	occupied := make(map[string]*configLocation)
	for _, location := range document.entries {
		if location.kind == adapter.ConfigField {
			occupied[adapter.CanonicalEntryKey(location.container, location.kind, location.key)] = location
		}
	}
	var edits []configEdit
	var additions []adapter.ConfigEntry
	rawByIdentity := make(map[string][]byte, len(desired))
	for owner, location := range previous {
		entry, keep := desiredByOwner[owner]
		if !keep {
			markTOMLRemoval(location, removedFields, removedElements, removedNativeGroups)
			continue
		}
		identity := adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)
		currentIdentity := adapter.CanonicalEntryKey(location.container, location.kind, location.key)
		sameLocation := identity == currentIdentity || (entry.Kind == adapter.ConfigElement && location.kind == adapter.ConfigElement && sameContainer(entry.Container, location.container))
		if sameLocation {
			written, err := document.written(entry)
			if err != nil {
				return nil, nil, conflict(CodeConfigConflict, document.path, err.Error())
			}
			rawByIdentity[identity] = written
			if !ownedEntryMatches(adapter.ConfigTOML, location, structuredEntryHash(adapter.ConfigTOML, entry.Container, entry.Kind, entry.Key, written)) {
				replacement := entry.EncodedValue
				if _, native := location.formatData.(*tomlNativeHookGroup); native {
					replacement = written
				}
				edits = append(edits, configEdit{start: location.valueStart, end: location.valueEnd, data: replacement})
			}
			delete(desiredByOwner, owner)
			continue
		}
		markTOMLRemoval(location, removedFields, removedElements, removedNativeGroups)
		additions = append(additions, entry)
		delete(desiredByOwner, owner)
	}
	for _, entry := range desiredByOwner {
		additions = append(additions, entry)
	}
	for _, entry := range additions {
		identity := adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)
		if entry.Kind == adapter.ConfigField {
			if existing := occupied[identity]; existing != nil && !tomlLocationRemoved(existing, removedFields, removedElements, removedNativeGroups) {
				return nil, nil, conflict(CodeConfigConflict, document.path, fmt.Sprintf("desired TOML field %q already exists without matching ownership", entry.Key))
			}
		} else {
			for _, location := range document.entries {
				if location.kind == adapter.ConfigElement && sameContainer(location.container, entry.Container) && bytes.Equal(location.raw, entry.EncodedValue) && !tomlLocationRemoved(location, removedFields, removedElements, removedNativeGroups) {
					return nil, nil, conflict(CodeDuplicateConfigEntry, document.path, "desired TOML array element is indistinguishable from an existing element")
				}
			}
		}
		rawByIdentity[identity] = append([]byte(nil), entry.EncodedValue...)
	}
	for field := range removedFields {
		edits = append(edits, configEdit{start: field.location.removeStart, end: field.location.removeEnd})
	}
	edits = append(edits, tomlArrayRemovalEdits(removedElements)...)
	for group := range removedNativeGroups {
		edits = append(edits, configEdit{start: group.start, end: group.end})
	}
	var genericAdditions []adapter.ConfigEntry
	var nativeAdditions []adapter.ConfigEntry
	for _, entry := range additions {
		if isNativeTOMLHookEntry(entry) {
			nativeAdditions = append(nativeAdditions, entry)
		} else {
			genericAdditions = append(genericAdditions, entry)
		}
	}
	insertionEdits, err := document.tomlInsertionEdits(genericAdditions, removedElements)
	if err != nil {
		return nil, nil, err
	}
	edits = append(edits, insertionEdits...)
	if len(nativeAdditions) != 0 {
		sort.Slice(nativeAdditions, func(left, right int) bool { return nativeAdditions[left].Key < nativeAdditions[right].Key })
		var inserted bytes.Buffer
		if len(document.content) != 0 && document.content[len(document.content)-1] != '\n' {
			inserted.Write(document.eol)
		}
		for _, entry := range nativeAdditions {
			// An empty inline array means "no hooks" for the event, so the
			// managed [[hooks.E]] group takes its place; TOML forbids both.
			for _, field := range document.fields {
				location := field.location
				if location.managed || location.key != entry.Container[1] || !sameContainer(location.container, entry.Container[:1]) {
					continue
				}
				if field.array == nil || len(bytes.TrimSpace(document.content[field.array.openStart+1:field.array.closeStart])) != 0 {
					key := strings.Join(entry.Container, ".")
					err := conflict(CodeConfigConflict, document.path, fmt.Sprintf("TOML key %q already holds a value that cannot coexist with a managed hook group", key))
					return nil, nil, diagnostic.WithAdvice(err, fmt.Sprintf("convert the existing handlers to [[%s]] array-of-tables form, preserve any comments, and retry", key))
				}
				if !removedFields[field] {
					removedFields[field] = true
					edits = append(edits, configEdit{start: location.removeStart, end: location.removeEnd})
				}
			}
			raw, renderErr := renderNativeTOMLHookEntry(entry, document.eol)
			if renderErr != nil {
				return nil, nil, conflict(CodeConfigConflict, document.path, renderErr.Error())
			}
			inserted.Write(raw)
			rawByIdentity[adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)] = append([]byte(nil), raw...)
		}
		edits = append(edits, configEdit{start: len(document.content), end: len(document.content), data: inserted.Bytes()})
	}
	if len(edits) == 0 {
		return document.content, rawByIdentity, nil
	}
	candidate, err := applyConfigEdits(document.content, edits)
	if err != nil {
		return nil, nil, conflict(CodeConfigConflict, document.path, err.Error())
	}
	if len(candidate) == 0 && len(desired) == 0 {
		return candidate, rawByIdentity, nil
	}
	if _, err := parseTOMLDocument(document.path, candidate, false); err != nil {
		return nil, nil, conflict(CodeConfigConflict, document.path, fmt.Sprintf("surgical TOML edits produced an invalid document: %v", err))
	}
	return candidate, rawByIdentity, nil
}

func (document *tomlDocument) unmanagedFragments(desired []adapter.ConfigEntry, wasShared bool) [][]byte {
	if document.missing {
		return nil
	}
	// apply replaces an empty [hooks] array with its event's managed group.
	replaced := map[string]bool{}
	for _, entry := range desired {
		if isNativeTOMLHookEntry(entry) {
			replaced[entry.Container[1]] = true
		}
	}
	var located []tomlUnmanagedFragment
	located = append(located, document.comments...)
	preserveMembers := func(array *tomlArray) {
		for _, member := range array.members {
			if !member.location.managed {
				located = append(located, tomlUnmanagedFragment{offset: member.start, raw: member.location.raw})
			}
		}
	}
	for _, field := range document.fields {
		if field.location.managed {
			continue
		}
		consumed := replaced[field.location.key] && sameContainer(field.location.container, []string{"hooks"})
		if field.array != nil && (!wasShared || len(field.array.members) != 0 || consumed) {
			preserveMembers(field.array)
			continue
		}
		// Preserve the surrounding inline table, including other keys, but
		// allow edits to owned elements inside its event arrays.
		start := field.location.valueStart
		for _, array := range field.inlineArrays {
			located = append(located, tomlUnmanagedFragment{offset: start, raw: document.content[start : array.openStart+1]})
			preserveMembers(array)
			start = array.closeStart
		}
		located = append(located, tomlUnmanagedFragment{offset: start, raw: document.content[start:field.location.valueEnd]})
	}
	for _, group := range document.nativeHookGroups {
		if !group.location.managed {
			located = append(located, tomlUnmanagedFragment{offset: group.start, raw: append([]byte(nil), group.location.raw...)})
		}
	}
	// Shared table headers survive field edits, including empty user tables.
	if wasShared {
		for _, section := range document.sections {
			if section.headerStart >= 0 {
				located = append(located, tomlUnmanagedFragment{offset: section.headerStart, raw: document.content[section.headerStart:section.headerEnd]})
			}
		}
	} else if section := document.sections[tomlPathKey([]string{"hooks"})]; section != nil {
		// A [hooks] table whose only fields are empty arrays is still user content.
		located = append(located, tomlUnmanagedFragment{offset: section.headerStart, raw: document.content[section.headerStart:section.headerEnd]})
	}
	sort.SliceStable(located, func(left, right int) bool { return located[left].offset < located[right].offset })
	fragments := make([][]byte, len(located))
	for index, fragment := range located {
		fragments[index] = fragment.raw
	}
	return fragments
}

func (document *tomlDocument) indexTOMLArray(parser *unstable.Parser, container []string, start, end int, node *unstable.Node) *tomlArray {
	array := &tomlArray{container: append([]string(nil), container...), openStart: start, closeStart: end - 1}
	cursor := start + 1
	iterator := node.Children()
	for iterator.Next() {
		child := iterator.Node()
		if child.Kind == unstable.Comment {
			document.comments = append(document.comments, tomlUnmanagedFragment{
				offset: int(child.Raw.Offset), raw: append([]byte(nil), parser.Raw(child.Raw)...),
			})
			continue
		}
		childStart := skipTOMLSeparators(document.content, cursor)
		childEnd := tomlValueEnd(document.content, childStart, child)
		cursor = childEnd
		member := &tomlArrayMember{start: childStart, end: childEnd, commaBefore: -1, commaAfter: -1, parent: array, index: len(array.members)}
		location := &configLocation{
			container: append([]string(nil), container...), kind: adapter.ConfigElement,
			raw:        append([]byte(nil), document.content[childStart:childEnd]...),
			valueStart: childStart, valueEnd: childEnd, removeStart: childStart, removeEnd: childEnd,
			formatData: member,
		}
		member.location = location
		array.members = append(array.members, member)
		document.entries = append(document.entries, location)
	}
	for index, member := range array.members {
		searchEnd := array.closeStart
		if index+1 < len(array.members) {
			searchEnd = array.members[index+1].start
		}
		if comma := bytes.IndexByte(document.content[member.end:searchEnd], ','); comma >= 0 {
			member.commaAfter = member.end + comma
			if index+1 < len(array.members) {
				array.members[index+1].commaBefore = member.commaAfter
			}
		}
	}
	document.arrays[tomlPathKey(container)] = array
	return array
}

func markTOMLRemoval(location *configLocation, fields map[*tomlField]bool, elements map[*tomlArray]map[int]bool, nativeGroups map[*tomlNativeHookGroup]bool) {
	switch typed := location.formatData.(type) {
	case *tomlField:
		fields[typed] = true
	case *tomlArrayMember:
		indexes := elements[typed.parent]
		if indexes == nil {
			indexes = make(map[int]bool)
			elements[typed.parent] = indexes
		}
		indexes[typed.index] = true
	case *tomlNativeHookGroup:
		nativeGroups[typed] = true
	}
}

func tomlLocationRemoved(location *configLocation, fields map[*tomlField]bool, elements map[*tomlArray]map[int]bool, nativeGroups map[*tomlNativeHookGroup]bool) bool {
	switch typed := location.formatData.(type) {
	case *tomlField:
		return fields[typed]
	case *tomlArrayMember:
		return elements[typed.parent][typed.index]
	case *tomlNativeHookGroup:
		return nativeGroups[typed]
	default:
		return false
	}
}

func tomlArrayRemovalEdits(removed map[*tomlArray]map[int]bool) []configEdit {
	var edits []configEdit
	for array, indexes := range removed {
		for start := 0; start < len(array.members); {
			if !indexes[start] {
				start++
				continue
			}
			end := start
			for end+1 < len(array.members) && indexes[end+1] {
				end++
			}
			first := array.members[start]
			last := array.members[end]
			removeStart, removeEnd := first.start, last.end
			switch {
			case start == 0 && end < len(array.members)-1:
				removeEnd = last.commaAfter + 1
			case start > 0 && end < len(array.members)-1:
				removeStart = first.commaBefore
				removeEnd = array.members[end+1].commaBefore
			case start > 0:
				removeStart = first.commaBefore
				if last.commaAfter >= 0 {
					removeEnd = last.commaAfter + 1
				}
			case start == 0 && end == len(array.members)-1 && last.commaAfter >= 0:
				removeEnd = last.commaAfter + 1
			}
			edits = append(edits, configEdit{start: removeStart, end: removeEnd})
			start = end + 1
		}
	}
	return edits
}

func (document *tomlDocument) tomlInsertionEdits(additions []adapter.ConfigEntry, removedElements map[*tomlArray]map[int]bool) ([]configEdit, error) {
	fieldsByTable := make(map[string][]adapter.ConfigEntry)
	elementsByArray := make(map[string][]adapter.ConfigEntry)
	for _, entry := range additions {
		if entry.Kind == adapter.ConfigField {
			fieldsByTable[tomlPathKey(entry.Container)] = append(fieldsByTable[tomlPathKey(entry.Container)], entry)
		} else {
			elementsByArray[tomlPathKey(entry.Container)] = append(elementsByArray[tomlPathKey(entry.Container)], entry)
		}
	}
	insertions := make(map[int]*bytes.Buffer)
	var missingTables [][]string
	var fieldTableKeys []string
	for tableKey := range fieldsByTable {
		fieldTableKeys = append(fieldTableKeys, tableKey)
	}
	sort.Strings(fieldTableKeys)
	for _, tableKey := range fieldTableKeys {
		entries := fieldsByTable[tableKey]
		section := document.sections[tableKey]
		if section == nil {
			if document.dottedContainers[tableKey] {
				return nil, diagnostic.WithAdvice(conflict(CodeConfigConflict, document.path, fmt.Sprintf("TOML table %q exists only through dotted keys", strings.Join(entries[0].Container, "."))), "add an explicit table before inserting managed fields")
			}
			missingTables = append(missingTables, append([]string(nil), entries[0].Container...))
			continue
		}
		sort.Slice(entries, func(left, right int) bool { return entries[left].Key < entries[right].Key })
		var inserted bytes.Buffer
		if section.insertAt > 0 && document.content[section.insertAt-1] != '\n' {
			inserted.Write(document.eol)
		}
		for _, entry := range entries {
			inserted.WriteString(encodeTOMLKey(entry.Key))
			inserted.WriteString(" = ")
			inserted.Write(entry.EncodedValue)
			inserted.Write(document.eol)
		}
		appendTOMLInsertion(insertions, section.insertAt, inserted.Bytes())
	}
	if len(missingTables) != 0 {
		sort.Slice(missingTables, func(left, right int) bool {
			return tomlPathKey(missingTables[left]) < tomlPathKey(missingTables[right])
		})
		var inserted bytes.Buffer
		if len(document.content) != 0 && document.content[len(document.content)-1] != '\n' {
			inserted.Write(document.eol)
		}
		for _, table := range missingTables {
			entries := fieldsByTable[tomlPathKey(table)]
			sort.Slice(entries, func(left, right int) bool { return entries[left].Key < entries[right].Key })
			inserted.WriteByte('[')
			inserted.WriteString(encodeTOMLPath(table))
			inserted.WriteByte(']')
			inserted.Write(document.eol)
			for _, entry := range entries {
				inserted.WriteString(encodeTOMLKey(entry.Key))
				inserted.WriteString(" = ")
				inserted.Write(entry.EncodedValue)
				inserted.Write(document.eol)
			}
		}
		appendTOMLInsertion(insertions, len(document.content), inserted.Bytes())
	}
	var arrayKeys []string
	for arrayKey := range elementsByArray {
		arrayKeys = append(arrayKeys, arrayKey)
	}
	sort.Strings(arrayKeys)
	for _, arrayKey := range arrayKeys {
		entries := elementsByArray[arrayKey]
		array := document.arrays[arrayKey]
		if array == nil {
			return nil, conflict(CodeConfigConflict, document.path, fmt.Sprintf("TOML array %q does not exist", strings.Join(entries[0].Container, ".")))
		}
		sort.Slice(entries, func(left, right int) bool { return entries[left].Key < entries[right].Key })
		kept := len(array.members) - len(removedElements[array])
		keptTrailingComma := kept > 0 && !removedElements[array][len(array.members)-1] && array.members[len(array.members)-1].commaAfter >= 0
		var inserted bytes.Buffer
		for index, entry := range entries {
			if kept+index > 0 && !(index == 0 && keptTrailingComma) {
				inserted.WriteString(", ")
			}
			inserted.Write(entry.EncodedValue)
		}
		appendTOMLInsertion(insertions, array.closeStart, inserted.Bytes())
	}
	positions := make([]int, 0, len(insertions))
	for position := range insertions {
		positions = append(positions, position)
	}
	sort.Ints(positions)
	edits := make([]configEdit, 0, len(positions))
	for _, position := range positions {
		edits = append(edits, configEdit{start: position, end: position, data: insertions[position].Bytes()})
	}
	return edits, nil
}

func appendTOMLInsertion(insertions map[int]*bytes.Buffer, position int, content []byte) {
	buffer := insertions[position]
	if buffer == nil {
		buffer = &bytes.Buffer{}
		insertions[position] = buffer
	}
	buffer.Write(content)
}

func renderNewTOML(desired []adapter.ConfigEntry, eol []byte) ([]byte, map[string][]byte, error) {
	fieldsByTable := make(map[string][]adapter.ConfigEntry)
	tablePaths := make(map[string][]string)
	arrayEntries := make(map[string][]adapter.ConfigEntry)
	var nativeHooks []adapter.ConfigEntry
	for _, entry := range desired {
		if isNativeTOMLHookEntry(entry) {
			nativeHooks = append(nativeHooks, entry)
			continue
		}
		if entry.Kind == adapter.ConfigField {
			key := tomlPathKey(entry.Container)
			fieldsByTable[key] = append(fieldsByTable[key], entry)
			tablePaths[key] = append([]string(nil), entry.Container...)
		} else {
			if len(entry.Container) == 0 {
				return nil, nil, fmt.Errorf("root TOML array elements require a named container")
			}
			table := entry.Container[:len(entry.Container)-1]
			key := tomlPathKey(table)
			arrayEntries[tomlPathKey(entry.Container)] = append(arrayEntries[tomlPathKey(entry.Container)], entry)
			tablePaths[key] = append([]string(nil), table...)
		}
	}
	var tableKeys []string
	for key := range tablePaths {
		tableKeys = append(tableKeys, key)
	}
	sort.Strings(tableKeys)
	rawByIdentity := make(map[string][]byte, len(desired))
	var out bytes.Buffer
	for tableIndex, tableKey := range tableKeys {
		table := tablePaths[tableKey]
		if len(table) != 0 {
			if tableIndex != 0 || out.Len() != 0 {
				out.Write(eol)
			}
			out.WriteByte('[')
			out.WriteString(encodeTOMLPath(table))
			out.WriteByte(']')
			out.Write(eol)
		}
		fields := fieldsByTable[tableKey]
		sort.Slice(fields, func(left, right int) bool { return fields[left].Key < fields[right].Key })
		for _, entry := range fields {
			out.WriteString(encodeTOMLKey(entry.Key))
			out.WriteString(" = ")
			out.Write(entry.EncodedValue)
			out.Write(eol)
			rawByIdentity[adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)] = append([]byte(nil), entry.EncodedValue...)
		}
		var arrays []string
		for arrayKey, entries := range arrayEntries {
			if tomlPathKey(entries[0].Container[:len(entries[0].Container)-1]) == tableKey {
				arrays = append(arrays, arrayKey)
			}
		}
		sort.Strings(arrays)
		for _, arrayKey := range arrays {
			entries := arrayEntries[arrayKey]
			sort.Slice(entries, func(left, right int) bool { return entries[left].Key < entries[right].Key })
			out.WriteString(encodeTOMLKey(entries[0].Container[len(entries[0].Container)-1]))
			out.WriteString(" = [")
			for index, entry := range entries {
				if index != 0 {
					out.WriteString(", ")
				}
				out.Write(entry.EncodedValue)
				rawByIdentity[adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)] = append([]byte(nil), entry.EncodedValue...)
			}
			out.WriteByte(']')
			out.Write(eol)
		}
	}
	sort.Slice(nativeHooks, func(left, right int) bool { return nativeHooks[left].Key < nativeHooks[right].Key })
	for _, entry := range nativeHooks {
		raw, err := renderNativeTOMLHookEntry(entry, eol)
		if err != nil {
			return nil, nil, err
		}
		if out.Len() != 0 && out.Bytes()[out.Len()-1] != '\n' {
			out.Write(eol)
		}
		out.Write(raw)
		rawByIdentity[adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)] = append([]byte(nil), raw...)
	}
	return out.Bytes(), rawByIdentity, nil
}

func tomlNodeKey(node *unstable.Node) []string {
	iterator := node.Key()
	var result []string
	for iterator.Next() {
		result = append(result, string(iterator.Node().Data))
	}
	return result
}

func firstTOMLKeyOffset(node *unstable.Node) int {
	iterator := node.Key()
	if iterator.Next() {
		return int(iterator.Node().Raw.Offset)
	}
	return 0
}

// lastTOMLKeyEnd returns the offset just past a table header's final key part.
// A Table expression carries no Raw span of its own, so the header's closing
// bracket is located from there.
func lastTOMLKeyEnd(node *unstable.Node) int {
	iterator := node.Key()
	end := 0
	for iterator.Next() {
		raw := iterator.Node().Raw
		if candidate := int(raw.Offset + raw.Length); candidate > end {
			end = candidate
		}
	}
	return end
}

// tomlHeaderTokenEnd returns the offset just past a table header's closing
// bracket, so a trailing comment on the header line stays outside the removal.
func tomlHeaderTokenEnd(content []byte, keyEnd int, arrayTable bool) int {
	brackets := 1
	if arrayTable {
		brackets = 2
	}
	offset := keyEnd
	for closed := 0; closed < brackets; {
		for offset < len(content) && (content[offset] == ' ' || content[offset] == '\t') {
			offset++
		}
		if offset >= len(content) || content[offset] != ']' {
			return keyEnd
		}
		offset++
		closed++
	}
	return offset
}

func tomlLineStart(content []byte, offset int) int {
	if offset > len(content) {
		offset = len(content)
	}
	if newline := bytes.LastIndexByte(content[:offset], '\n'); newline >= 0 {
		return newline + 1
	}
	return 0
}

func tomlAssignmentValueStart(content []byte, expression *unstable.Node) (int, error) {
	start := int(expression.Raw.Offset)
	end := int(expression.Raw.Offset + expression.Raw.Length)
	quote := byte(0)
	escaped := false
	for offset := start; offset < end; offset++ {
		character := content[offset]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if quote == '"' && character == '\\' {
				escaped = true
				continue
			}
			if character == quote {
				quote = 0
			}
			continue
		}
		if character == '\'' || character == '"' {
			quote = character
			continue
		}
		if character == '=' {
			offset++
			for offset < end && (content[offset] == ' ' || content[offset] == '\t') {
				offset++
			}
			return offset, nil
		}
	}
	return 0, fmt.Errorf("TOML key/value expression at offset %d has no assignment", start)
}

func tomlPathKey(path []string) string {
	return adapter.CanonicalEntryKey(path, "", "")
}

// tomlIdentities assigns every table path an identity for duplicate detection.
// Name segments are prefixed with "k" and array element indexes with "i", so no
// quoted key can collide with an index.
type tomlIdentities struct {
	arrays   map[string]bool // identity of each path declared with [[ ]]
	elements map[string]int  // elements declared so far, by array identity
}

func newTOMLIdentities() *tomlIdentities {
	return &tomlIdentities{arrays: make(map[string]bool), elements: make(map[string]int)}
}

func tomlIdentityKeys(parts []string) []string {
	out := make([]string, len(parts))
	for index, part := range parts {
		out[index] = "k" + part
	}
	return out
}

// resolve walks a header path, descending into the current element of every
// array of tables it passes through.
func (identities *tomlIdentities) resolve(path []string) []string {
	var out []string
	for _, part := range path {
		out = append(out, "k"+part)
		if key := tomlPathKey(out); identities.arrays[key] {
			out = append(out, "i"+strconv.Itoa(identities.elements[key]-1))
		}
	}
	return out
}

// header returns the identity of a [table] or the new element of a [[table]].
// It reports false when a path switches between the two forms; seenTables holds
// the identities of explicitly declared tables.
func (identities *tomlIdentities) header(path []string, array bool, seenTables map[string]bool) ([]string, bool) {
	identity := identities.resolve(path[:len(path)-1])
	identity = append(identity, "k"+path[len(path)-1])
	key := tomlPathKey(identity)
	if !array {
		return identity, !identities.arrays[key]
	}
	if !identities.arrays[key] && seenTables[key] {
		return nil, false
	}
	identities.arrays[key] = true
	identities.elements[key]++
	return append(identity, "i"+strconv.Itoa(identities.elements[key]-1)), true
}

func (identities *tomlIdentities) isArray(identity []string) bool {
	return identities.arrays[tomlPathKey(identity)]
}

func tomlPathOrPrefixSeen(path []string, seen map[string]bool) bool {
	for length := 1; length <= len(path); length++ {
		if seen[tomlPathKey(path[:length])] {
			return true
		}
	}
	return false
}

func tomlStrictPrefixSeen(path []string, seen map[string]bool) bool {
	for length := 1; length < len(path); length++ {
		if seen[tomlPathKey(path[:length])] {
			return true
		}
	}
	return false
}

func encodeTOMLPath(path []string) string {
	encoded := make([]string, len(path))
	for index, segment := range path {
		encoded[index] = encodeTOMLKey(segment)
	}
	return strings.Join(encoded, ".")
}

func encodeTOMLKey(key string) string {
	if bareTOMLKeyPattern.MatchString(key) {
		return key
	}
	return strconv.Quote(key)
}

// The parser supplies complete spans for scalar values and assignments. For
// containers it supplies children, so only separators and the closing token
// remain to be counted. Delimiters inside multiline strings never participate.
func tomlValueEnd(content []byte, start int, node *unstable.Node) int {
	if node.Kind != unstable.Array && node.Kind != unstable.InlineTable {
		return int(node.Raw.Offset + node.Raw.Length)
	}
	cursor := start + 1
	children := node.Children()
	for children.Next() {
		child := children.Node()
		if child.Kind != unstable.Comment {
			cursor = tomlValueEnd(content, skipTOMLSeparators(content, cursor), child)
		}
	}
	return skipTOMLSeparators(content, cursor) + 1
}

// Called only within a container already validated by the TOML parser.
func skipTOMLSeparators(content []byte, offset int) int {
	for offset < len(content) {
		switch content[offset] {
		case ' ', '\t', '\r', '\n', ',':
			offset++
		case '#':
			offset = tomlLineEnd(content, offset)
		default:
			return offset
		}
	}
	return offset
}

func checkTOMLInlineDuplicates(parser *unstable.Parser, node *unstable.Node, prefix []string, path string) error {
	if node == nil {
		return nil
	}
	if node.Kind == unstable.Array {
		iterator := node.Children()
		for iterator.Next() {
			if err := checkTOMLInlineDuplicates(parser, iterator.Node(), prefix, path); err != nil {
				return err
			}
		}
		return nil
	}
	if node.Kind != unstable.InlineTable {
		return nil
	}
	seen := make(map[string]bool)
	iterator := node.Children()
	for iterator.Next() {
		child := iterator.Node()
		if child.Kind != unstable.KeyValue {
			continue
		}
		key := append(append([]string(nil), prefix...), tomlNodeKey(child)...)
		encoded := tomlPathKey(key)
		if seen[encoded] {
			return conflict(CodeDuplicateConfigEntry, path, fmt.Sprintf("TOML inline key %q is defined more than once", strings.Join(key, ".")))
		}
		seen[encoded] = true
		if err := checkTOMLInlineDuplicates(parser, child.Value(), key, path); err != nil {
			return err
		}
	}
	return nil
}
