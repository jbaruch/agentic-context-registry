package codecensus

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
)

// Target identifies a field by its declaring type, not a local/import name.
// Registered is the allowed vocabulary at this output boundary. AllowEmpty is
// for boundaries that normalize an empty code before rendering it.
type Target struct {
	Package, Type, Field, Namespace string
	Registered                      []string
	AllowEmpty                      bool
}

// Diagnostic locates an unregistered literal or an unproven source expression.
type Diagnostic struct {
	Position           token.Position
	Namespace, Message string
}

func (d Diagnostic) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", d.Position.Filename, d.Position.Line, d.Namespace, d.Message)
}

// Result contains sorted code sets and deterministic, deduplicated diagnostics.
type Result struct {
	Codes       map[string][]string
	Diagnostics []Diagnostic
}

type value struct {
	text    string
	pos     token.Pos
	unknown bool
}

// Nodes in the shared vocabulary graph belong to fields, globals, and the
// existing closed-source parameter summaries. Local reaching facts refer to
// these nodes, but never put a local cell identity in this graph.
type node struct {
	id           int
	values       []value
	edges        map[*node]bool
	unknownInput *node
}

type census struct {
	*sourceImporter
	fields     map[types.Object]*node
	params     map[types.Object]*node
	globals    map[types.Object]*node
	constants  map[value]*node
	signatures map[signatureShape][]bodySignature
	funcs      map[*types.Func]*body
	literals   map[*ast.FuncLit]*body
	captured   map[types.Object]bool

	nextID       int
	applications map[applicationKey]*application
	queue        []*workItem
	pending      map[*workItem]bool
	exports      map[*node]map[string]*flow
	readers      map[*node]map[*workItem]bool
	inputs       map[*node]bool
	escapeSites  map[int]*node
	unresolved   bool
	waiting      map[*workItem]bool
}

// Analyze checks supplied source bodies. Constants, lexical local assignments,
// branch joins, direct helper arguments and typed field forwarding are followed.
// Other string-producing expressions fail closed when they reach a target.
// Field vocabularies and helper parameters are joined across the supplied
// program; this is a closed-source census, not a proof about external embedders.
func Analyze(sources []Source, fallback types.Importer, targets []Target) (Result, error) {
	parsed, err := parse(sources, fallback)
	if err != nil {
		return Result{}, err
	}
	c := newCensus(parsed)
	c.record()
	c.solve()
	for obj, n := range c.params {
		if len(n.edges) == 0 {
			n.values = append(n.values, value{pos: obj.Pos(), unknown: true})
		}
	}
	for obj, n := range c.fields {
		if len(n.edges) == 0 {
			n.values = append(n.values, value{pos: obj.Pos(), unknown: true})
		}
	}
	result := Result{Codes: map[string][]string{}}
	seen := map[string]bool{}
	for _, target := range targets {
		p := c.packages[target.Package]
		if p == nil {
			return result, fmt.Errorf("census target package %s is absent", target.Package)
		}
		obj := p.Scope().Lookup(target.Type)
		if obj == nil {
			return result, fmt.Errorf("census target type %s.%s is absent", target.Package, target.Type)
		}
		field, _, _ := types.LookupFieldOrMethod(obj.Type(), true, p, target.Field)
		if field == nil {
			return result, fmt.Errorf("census target field %s.%s.%s is absent", target.Package, target.Type, target.Field)
		}
		root := c.fields[field]
		if root == nil {
			return result, fmt.Errorf("census target %s.%s.%s has no source writes", target.Package, target.Type, target.Field)
		}
		registered := map[string]bool{}
		for _, code := range target.Registered {
			registered[code] = true
		}
		codes := map[string]bool{}
		values := c.resolve(root, map[*node]bool{})
		if len(values) == 0 {
			values = []value{{pos: field.Pos(), unknown: true}}
		}
		for _, v := range values {
			if !v.unknown && v.text == "" && target.AllowEmpty {
				continue
			}
			message := ""
			if v.unknown {
				message = "cannot prove code expression; use a constant or a supported assignment flow"
			} else {
				codes[v.text] = true
				if !registered[v.text] {
					message = fmt.Sprintf("unregistered code %q", v.text)
				}
			}
			if message != "" {
				d := Diagnostic{c.fset.Position(v.pos), target.Namespace, message}
				key := d.String()
				if !seen[key] {
					seen[key] = true
					result.Diagnostics = append(result.Diagnostics, d)
				}
			}
		}
		for code := range codes {
			result.Codes[target.Namespace] = append(result.Codes[target.Namespace], code)
		}
		sort.Strings(result.Codes[target.Namespace])
	}
	sort.Slice(result.Diagnostics, func(i, j int) bool {
		a, b := result.Diagnostics[i], result.Diagnostics[j]
		if a.Position.Filename != b.Position.Filename {
			return a.Position.Filename < b.Position.Filename
		}
		if a.Position.Line != b.Position.Line {
			return a.Position.Line < b.Position.Line
		}
		return a.String() < b.String()
	})
	return result, nil
}
func (c *census) resolve(n *node, seen map[*node]bool) []value {
	if n == nil || seen[n] {
		return nil
	}
	seen[n] = true
	result := append([]value(nil), n.values...)
	for edge := range n.edges {
		result = append(result, c.resolve(edge, seen)...)
	}
	return result
}

// convertFields follows corresponding fields of a type-checked conversion.
// Pointers and slices share storage, so writes through either type reach both
// vocabularies. Value conversions only forward from source to destination.
func (c *census) convertFields(dst, src types.Type, shared bool, seen map[[2]types.Type]bool) {
	pair := [2]types.Type{dst, src}
	if seen[pair] {
		return
	}
	seen[pair] = true
	switch d := dst.Underlying().(type) {
	case *types.Pointer:
		if s, ok := src.Underlying().(*types.Pointer); ok {
			c.convertFields(d.Elem(), s.Elem(), true, seen)
		} else if _, ok := src.Underlying().(*types.Slice); ok {
			// A slice-to-array-pointer conversion aliases the slice's elements.
			c.convertFields(d.Elem(), src, true, seen)
		}
	case *types.Slice:
		if s, ok := src.Underlying().(*types.Slice); ok {
			c.convertFields(d.Elem(), s.Elem(), true, seen)
		}
	case *types.Array:
		switch s := src.Underlying().(type) {
		case *types.Array:
			c.convertFields(d.Elem(), s.Elem(), shared, seen)
		case *types.Slice:
			c.convertFields(d.Elem(), s.Elem(), shared, seen)
		}
	case *types.Struct:
		if s, ok := src.Underlying().(*types.Struct); ok {
			for i := 0; i < d.NumFields(); i++ {
				df, sf := d.Field(i), s.Field(i)
				if isString(df.Type()) {
					dn, sn := c.field(df), c.field(sf)
					if dn != sn {
						c.link(dn, sn)
						if shared {
							c.link(sn, dn)
						}
					}
				} else {
					c.convertFields(df.Type(), sf.Type(), shared, seen)
				}
			}
		}
	}
}

func isFunction(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

func isString(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}
