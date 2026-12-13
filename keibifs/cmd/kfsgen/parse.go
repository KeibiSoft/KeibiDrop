package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// schema is what kfsgen generates from: the named types, the records and
// the operations of one schema package.
type schema struct {
	Source  string
	Pkg     string
	Types   []named
	Spans   []named // []byte types: an offset and a length into a slot's variable area
	Records []*record
	Ops     []*op
}

type named struct {
	Name, Basic, Doc string
}

type record struct {
	Name      string
	Doc       string
	FixedOnly bool     // kfs:record=fixed: the fixed layout only, no other encodings
	Fields    []*field // in bit order: the order of every packed encoding
	Fixed     []*field // in fixed-layout order: widest first, then by bit
	Size      int      // bytes of the fixed layout
	Masks     []mask
	Sets      []set // a layout per named set
}

// set is the fixed layout of one named set: its fields at constant offsets,
// widest first, the record padded to 8 bytes so every field stays aligned.
type set struct {
	Mask, Short string
	Fields      []setField
	Size        int
}

type setField struct {
	F   *field
	Off int
}

type field struct {
	Name, Type, Basic string
	Bit, Width, Off   int
	Signed, Bool      bool
}

type mask struct {
	Name string
	Bits uint64
	Doc  string
	Page bool // travels in pages: one record per entry, after the previous one
}

var basicWidth = map[string]int{
	"bool": 1, "uint8": 1, "int8": 1, "uint16": 2, "int16": 2,
	"uint32": 4, "int32": 4, "uint64": 8, "int64": 8,
}

// parse reads every non-test Go file of dir.
func parse(dir string) (*schema, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	s := &schema{}
	fset := token.NewFileSet()
	var decls []*ast.GenDecl
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		s.Source = joinSource(s.Source, filepath.Base(path))
		for _, d := range f.Decls {
			if g, ok := d.(*ast.GenDecl); ok {
				decls = append(decls, g)
			}
		}
	}
	// Named types first: records refer to them.
	basic := map[string]string{}
	for _, g := range decls {
		if g.Tok != token.TYPE {
			continue
		}
		for _, sp := range g.Specs {
			ts := sp.(*ast.TypeSpec)
			if at, ok := ts.Type.(*ast.ArrayType); ok && at.Len == nil {
				if elt, ok := at.Elt.(*ast.Ident); ok && elt.Name == "byte" {
					s.Spans = append(s.Spans, named{ts.Name.Name, "[]byte", docOf(g.Doc, ts.Doc)})
				}
				continue
			}
			id, ok := ts.Type.(*ast.Ident)
			if !ok {
				continue
			}
			if _, ok := basicWidth[id.Name]; !ok {
				return nil, fmt.Errorf("type %s: underlying type %s has no fixed width", ts.Name.Name, id.Name)
			}
			basic[ts.Name.Name] = id.Name
			s.Types = append(s.Types, named{ts.Name.Name, id.Name, docOf(g.Doc, ts.Doc)})
		}
	}
	byName := map[string]*record{}
	for _, g := range decls {
		if g.Tok != token.TYPE {
			continue
		}
		for _, sp := range g.Specs {
			ts := sp.(*ast.TypeSpec)
			st, ok := ts.Type.(*ast.StructType)
			fixedOnly := hasDirective(g.Doc, "kfs:record=fixed")
			if !ok || !(fixedOnly || hasDirective(g.Doc, "kfs:record")) {
				continue
			}
			r, err := parseRecord(ts.Name.Name, docOf(g.Doc, ts.Doc), st, basic)
			if err != nil {
				return nil, fmt.Errorf("record %s: %v", ts.Name.Name, err)
			}
			r.FixedOnly = fixedOnly
			s.Records = append(s.Records, r)
			byName[r.Name] = r
		}
	}
	for _, g := range decls {
		if g.Tok != token.CONST {
			continue
		}
		target := directiveValue(g.Doc, "kfs:mask=")
		if target == "" {
			continue
		}
		page := strings.HasSuffix(target, ",page")
		target = strings.TrimSuffix(target, ",page")
		r := byName[target]
		if r == nil {
			return nil, fmt.Errorf("kfs:mask=%s: no such record", target)
		}
		for _, sp := range g.Specs {
			vs := sp.(*ast.ValueSpec)
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok || len(vs.Names) != 1 {
				return nil, fmt.Errorf("mask %s: want one name = one integer literal", vs.Names[0].Name)
			}
			v, err := strconv.ParseUint(lit.Value, 0, 64)
			if err != nil {
				return nil, err
			}
			if v&^r.all() != 0 {
				return nil, fmt.Errorf("mask %s: bits %#x are not fields of %s", vs.Names[0].Name, v&^r.all(), r.Name)
			}
			r.Masks = append(r.Masks, mask{vs.Names[0].Name, v, strings.TrimSpace(vs.Comment.Text()), page})
			r.Sets = append(r.Sets, layoutSet(r, vs.Names[0].Name, v))
		}
	}
	// A record's mask type is generated with the record.
	types := s.Types[:0]
	for _, t := range s.Types {
		if !strings.HasSuffix(t.Name, "Mask") || byName[strings.TrimSuffix(t.Name, "Mask")] == nil {
			types = append(types, t)
		}
	}
	s.Types = types
	for _, g := range decls {
		if g.Tok != token.TYPE {
			continue
		}
		dir := directiveValue(g.Doc, "kfs:op=")
		if dir == "" {
			continue
		}
		ts := g.Specs[0].(*ast.TypeSpec)
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return nil, fmt.Errorf("op %s: not a struct", ts.Name.Name)
		}
		o, err := parseOp(s, ts.Name.Name, docOf(g.Doc, ts.Doc), dir, st, basic, byName)
		if err != nil {
			return nil, fmt.Errorf("op %s: %v", ts.Name.Name, err)
		}
		s.Ops = append(s.Ops, o)
	}
	sort.SliceStable(s.Ops, func(i, j int) bool { return s.Ops[i].Code < s.Ops[j].Code })
	for i := 1; i < len(s.Ops); i++ {
		if s.Ops[i].Code == s.Ops[i-1].Code {
			return nil, fmt.Errorf("ops %s and %s share code %d", s.Ops[i-1].Name, s.Ops[i].Name, s.Ops[i].Code)
		}
	}
	return s, nil
}

func parseRecord(name, doc string, st *ast.StructType, basic map[string]string) (*record, error) {
	r := &record{Name: name, Doc: doc}
	seen := map[int]string{}
	for _, fl := range st.Fields.List {
		id, ok := fl.Type.(*ast.Ident)
		if !ok || len(fl.Names) != 1 || fl.Tag == nil {
			return nil, fmt.Errorf("every field needs one name, a plain type and a kfs tag")
		}
		f := &field{Name: fl.Names[0].Name, Type: id.Name, Basic: id.Name}
		if b, ok := basic[id.Name]; ok {
			f.Basic = b
		}
		w, ok := basicWidth[f.Basic]
		if !ok {
			return nil, fmt.Errorf("field %s: type %s has no fixed width", f.Name, f.Type)
		}
		f.Width, f.Signed, f.Bool = w, f.Basic[0] == 'i', f.Basic == "bool"
		tag, _ := strconv.Unquote(fl.Tag.Value)
		v := reflect.StructTag(tag).Get("kfs")
		if !strings.HasPrefix(v, "bit=") {
			return nil, fmt.Errorf("field %s: tag wants kfs:\"bit=N\"", f.Name)
		}
		bit, err := strconv.Atoi(strings.TrimPrefix(v, "bit="))
		if err != nil || bit < 0 || bit > 63 {
			return nil, fmt.Errorf("field %s: bad bit %q", f.Name, v)
		}
		if other, dup := seen[bit]; dup {
			return nil, fmt.Errorf("fields %s and %s share bit %d", other, f.Name, bit)
		}
		seen[bit] = f.Name
		f.Bit = bit
		r.Fields = append(r.Fields, f)
	}
	sort.SliceStable(r.Fields, func(i, j int) bool { return r.Fields[i].Bit < r.Fields[j].Bit })
	r.Fixed = append([]*field(nil), r.Fields...)
	sort.SliceStable(r.Fixed, func(i, j int) bool { return r.Fixed[i].Width > r.Fixed[j].Width })
	for _, f := range r.Fixed {
		f.Off = r.Size
		r.Size += f.Width
	}
	r.Size = (r.Size + 7) &^ 7
	return r, nil
}

func layoutSet(r *record, name string, m uint64) set {
	st := set{Mask: name, Short: strings.TrimPrefix(name, r.Name)}
	for _, f := range r.Fixed {
		if m&(1<<uint(f.Bit)) != 0 {
			st.Fields = append(st.Fields, setField{f, st.Size})
			st.Size += f.Width
		}
	}
	st.Size = (st.Size + 7) &^ 7
	return st
}

func (r *record) all() uint64 {
	var m uint64
	for _, f := range r.Fields {
		m |= 1 << uint(f.Bit)
	}
	return m
}

func docOf(groups ...*ast.CommentGroup) string {
	var lines []string
	for _, g := range groups {
		if g == nil {
			continue
		}
		for _, l := range strings.Split(strings.TrimSpace(g.Text()), "\n") {
			if strings.HasPrefix(l, "kfs:") {
				continue
			}
			lines = append(lines, l)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func hasDirective(g *ast.CommentGroup, d string) bool {
	if g == nil {
		return false
	}
	for _, c := range g.List {
		if strings.TrimSpace(strings.TrimPrefix(c.Text, "//")) == d {
			return true
		}
	}
	return false
}

func directiveValue(g *ast.CommentGroup, prefix string) string {
	if g == nil {
		return ""
	}
	for _, c := range g.List {
		t := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
		if strings.HasPrefix(t, prefix) {
			return strings.TrimPrefix(t, prefix)
		}
	}
	return ""
}

func joinSource(a, b string) string {
	if a == "" {
		return "schema/" + b
	}
	return a + ", schema/" + b
}
