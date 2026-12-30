package skillquality

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// Validate against the same embedded schema that every native runner receives.
var compiledReviewSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	const resource = "urn:acr:skill-review"
	var document any
	if err := json.Unmarshal(reviewSchema, &document); err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(resource, document); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
})

// A model can put skill text in a property name, so repeat only schema names.
func diagnosticField(name string) string {
	if bytes.Contains(reviewSchema, []byte(strconv.Quote(name))) {
		return name
	}
	return "<redacted>"
}

func decodeReview(response []byte, dest any, allowExtra bool, ignored *bool) error {
	if len(response) > maxResponseBytes {
		return fmt.Errorf("review too large (limit %d bytes)", maxResponseBytes)
	}
	var value any
	if err := json.Unmarshal(response, &value); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) && len(bytes.TrimSpace(response)) > 0 {
			return errors.New("truncated JSON review")
		}
		if syntax, ok := errors.AsType[*jsontext.SyntacticError](err); ok && errors.Is(syntax, jsontext.ErrDuplicateName) {
			return fmt.Errorf("duplicate field %s", diagnosticField(syntax.JSONPointer.LastToken()))
		}
		if semantic, ok := errors.AsType[*json.SemanticError](err); ok {
			return fmt.Errorf("invalid numeric value in field %s", diagnosticField(semantic.JSONPointer.LastToken()))
		}
		return errors.New("review is not JSON")
	}
	schema, err := compiledReviewSchema()
	if err != nil {
		return fmt.Errorf("cannot compile built-in review schema: %w", err)
	}
	if err := schema.Validate(value); err != nil {
		if issue, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
			if !allowExtra || !onlyAdditionalProperties(issue) {
				return errors.New(schemaFailure(issue))
			}
			*ignored = true
		} else {
			return errors.New("cannot validate review object")
		}
	}
	if err := json.Unmarshal(response, dest); err != nil {
		// A schema integer can still exceed the Go field's range.
		if issue, ok := errors.AsType[*json.SemanticError](err); ok {
			return fmt.Errorf("invalid field %s: number too large", issue.JSONPointer)
		}
		return errors.New("cannot decode validated review")
	}
	return nil
}

// Only schema paths, array indexes and bounded field names belong in errors.
// Choose a stable diagnostic if several fields fail in an unordered object.
func schemaFailure(issue *jsonschema.ValidationError) string {
	if len(issue.Causes) > 0 {
		first := schemaFailure(issue.Causes[0])
		for _, cause := range issue.Causes[1:] {
			first = min(first, schemaFailure(cause))
		}
		return first
	}
	path := "review"
	if len(issue.InstanceLocation) > 0 {
		path += "." + strings.Join(issue.InstanceLocation, ".")
	}
	switch k := issue.ErrorKind.(type) {
	case *kind.Required:
		return "missing field " + path + "." + slices.Min(k.Missing)
	case *kind.AdditionalProperties:
		return "extra field " + path + "." + diagnosticField(slices.Min(k.Properties))
	case *kind.Type:
		return "invalid field " + path + ": expected " + strings.Join(k.Want, " or ") + " (wrong type)"
	case *kind.Enum:
		rule := "not an allowed value"
		if text, ok := k.Got.(string); ok && strings.TrimSpace(text) == "" {
			rule = "blank"
		}
		return "invalid field " + path + ": " + rule
	case *kind.MaxLength:
		return "invalid field " + path + ": too long"
	case *kind.Minimum:
		return "invalid field " + path + ": must be at least " + k.Want.RatString()
	}
	return "invalid field " + path
}

// Unknown members are discarded by the typed decoder. Every other schema
// failure, including a misspelling that leaves a required member absent, binds.
func onlyAdditionalProperties(issue *jsonschema.ValidationError) bool {
	if len(issue.Causes) == 0 {
		_, ok := issue.ErrorKind.(*kind.AdditionalProperties)
		return ok
	}
	for _, cause := range issue.Causes {
		if !onlyAdditionalProperties(cause) {
			return false
		}
	}
	return true
}
