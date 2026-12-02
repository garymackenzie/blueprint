package desired

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Parse decodes the YAML documents in data, read from file (used only in
// problems). It walks the YAML node tree against the Go types, so unknown
// fields, duplicate keys and wrong types are reported at their line and
// column (ADR-0021). It returns the documents that decoded cleanly; Parse
// doesn't run Validate.
func Parse(file string, data []byte) ([]Doc, ValidationErrors) {
	var docs []Doc
	var probs ValidationErrors
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var root yaml.Node
		err := dec.Decode(&root)
		if errors.Is(err, io.EOF) {
			return docs, probs
		}
		if err != nil {
			return docs, append(probs, syntaxProblem(file, err))
		}
		if len(root.Content) == 0 || root.Content[0].Tag == "!!null" { // an empty document
			continue
		}
		d, ps := decodeDoc(file, root.Content[0])
		probs = append(probs, ps...)
		if len(ps) == 0 {
			docs = append(docs, d)
		}
	}
}

var lineRE = regexp.MustCompile(`line (\d+)`)

func syntaxProblem(file string, err error) ValidationError {
	p := ValidationError{File: file, Msg: strings.TrimPrefix(err.Error(), "yaml: ")}
	if m := lineRE.FindStringSubmatch(err.Error()); m != nil {
		p.Line, _ = strconv.Atoi(m[1])
		p.Col = 1
	}
	return p
}

func decodeDoc(file string, n *yaml.Node) (Doc, ValidationErrors) {
	c := &converter{src: &Source{File: file, pos: map[string]Pos{}}}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if k, v := n.Content[i], n.Content[i+1]; k.Value == "apiVersion" && v.Value != APIVersion {
				return Doc{}, ValidationErrors{{
					File: file, Pos: Pos{v.Line, v.Column}, Path: Path{"apiVersion"},
					Msg: fmt.Sprintf("unsupported apiVersion %q; want %q", v.Value, APIVersion),
				}}
			}
		}
	}
	tree := c.value(n, reflect.TypeFor[Doc](), nil)
	if len(c.probs) > 0 {
		return Doc{}, c.probs
	}
	var d Doc
	raw, err := json.Marshal(tree)
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		dec.UseNumber() // free-form numbers keep every digit
		err = dec.Decode(&d)
	}
	if err != nil { // the walk accepted something the JSON decoder doesn't: a bug here
		return Doc{}, ValidationErrors{problemAt(c.src, nil, "decoding: %v", err)}
	}
	d.Source = c.src
	return d, nil
}

// converter turns a YAML node tree into JSON-compatible values shaped by
// a Go type, recording positions and problems.
type converter struct {
	src   *Source
	probs ValidationErrors
}

func (c *converter) fail(n *yaml.Node, p Path, format string, args ...any) any {
	c.probs = append(c.probs, ValidationError{File: c.src.File, Pos: Pos{n.Line, n.Column}, Path: p, Msg: fmt.Sprintf(format, args...)})
	return nil
}

func describe(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a list"
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			return "null"
		}
		return fmt.Sprintf("%q", n.Value)
	default:
		return "an alias"
	}
}

func (c *converter) value(n *yaml.Node, t reflect.Type, p Path) any {
	if _, ok := c.src.pos[p.String()]; !ok {
		c.src.pos[p.String()] = Pos{n.Line, n.Column}
	}
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return c.fail(n, p, "YAML anchors and aliases aren't supported")
	}
	isNull := n.Kind == yaml.ScalarNode && n.Tag == "!!null"
	switch t.Kind() {
	case reflect.Pointer:
		if isNull {
			return nil
		}
		return c.value(n, t.Elem(), p)
	case reflect.Interface:
		return c.free(n, p)
	case reflect.String:
		if n.Kind != yaml.ScalarNode || isNull {
			return c.fail(n, p, "want a string, got %s", describe(n))
		}
		return n.Value
	case reflect.Bool:
		if b, err := strconv.ParseBool(n.Value); err == nil && n.Tag == "!!bool" {
			return b
		}
		return c.fail(n, p, "want true or false, got %s", describe(n))
	case reflect.Int, reflect.Int32, reflect.Int64:
		if i, err := strconv.ParseInt(n.Value, 0, 32); err == nil && n.Tag == "!!int" {
			return i
		}
		return c.fail(n, p, "want a whole number, got %s", describe(n))
	case reflect.Slice:
		if n.Kind != yaml.SequenceNode {
			return c.fail(n, p, "want a list, got %s", describe(n))
		}
		out := make([]any, 0, len(n.Content))
		for i, item := range n.Content {
			out = append(out, c.value(item, t.Elem(), p.Child(strconv.Itoa(i))))
		}
		return out
	case reflect.Map, reflect.Struct:
		return c.mapping(n, t, p)
	default:
		return c.fail(n, p, "unsupported type %s", t) // a type added to types.go and not here
	}
}

// mapping converts a mapping into a map (any key) or a struct (known
// fields only).
func (c *converter) mapping(n *yaml.Node, t reflect.Type, p Path) any {
	if n.Kind != yaml.MappingNode {
		return c.fail(n, p, "want a mapping, got %s", describe(n))
	}
	var fields map[string]reflect.Type
	if t.Kind() == reflect.Struct {
		fields = jsonFields(t)
	}
	out := map[string]any{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode || k.Tag == "!!null" || k.Value == "<<" {
			c.fail(k, p, "keys must be plain strings, got %s", describe(k))
			continue
		}
		kp := p.Child(k.Value)
		if _, dup := out[k.Value]; dup {
			c.fail(k, kp, "duplicate key")
			continue
		}
		c.src.pos[kp.String()] = Pos{k.Line, k.Column}
		var et reflect.Type
		if fields != nil {
			ft, ok := fields[k.Value]
			if !ok {
				c.fail(k, kp, "unknown field")
				out[k.Value] = nil
				continue
			}
			et = ft
		} else {
			et = t.Elem()
		}
		out[k.Value] = c.value(v, et, kp)
	}
	return out
}

// jsonFields maps a struct's JSON field names to their types, flattening
// embedded structs as encoding/json does.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case name == "-" || !f.IsExported():
		case f.Anonymous && name == "":
			for k, v := range jsonFields(f.Type) {
				out[k] = v
			}
		default:
			out[name] = f.Type
		}
	}
	return out
}

// free converts free-form YAML (Helm values, manifests, config) to JSON
// values.
func (c *converter) free(n *yaml.Node, p Path) any {
	switch n.Kind {
	case yaml.MappingNode:
		return c.mapping(n, reflect.TypeFor[map[string]any](), p)
	case yaml.SequenceNode:
		return c.value(n, reflect.TypeFor[[]any](), p)
	case yaml.ScalarNode:
	default:
		return c.fail(n, p, "YAML anchors and aliases aren't supported")
	}
	switch n.Tag {
	case "!!null":
		return nil
	case "!!bool":
		b, _ := strconv.ParseBool(n.Value)
		return b
	case "!!int":
		if i, err := strconv.ParseInt(n.Value, 0, 64); err == nil {
			return i
		}
		return c.fail(n, p, "number %s is out of range", n.Value)
	case "!!float":
		if f, err := strconv.ParseFloat(n.Value, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f
		}
		return c.fail(n, p, "number %s can't be stored as JSON", n.Value)
	case "!!str", "!!timestamp", "!!binary":
		return n.Value
	}
	return c.fail(n, p, "unsupported YAML tag %s", n.Tag)
}
