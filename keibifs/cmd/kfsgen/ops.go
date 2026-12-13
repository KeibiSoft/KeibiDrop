package main

import (
	"fmt"
	"go/ast"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// op is one operation: its request and reply fields, each laid out at
// constant offsets in the slot's request or reply area.
type op struct {
	Name, Doc, FSKit string
	Code             int
	Cgofuse          []string
	In, Out          []*opField
	InSize, OutSize  int
}

// opField is one field of a request or a reply.
type opField struct {
	Name, Type string
	Kind       string // "scalar", "span", "record" (mask then fixed layout) or "mask"
	F          *field // the scalar's width and signedness
	Rec        *record
	Off, Size  int
}

func parseOp(s *schema, name, doc, dir string, st *ast.StructType, basic map[string]string, recs map[string]*record) (*op, error) {
	o := &op{Name: name, Doc: doc}
	for i, part := range strings.Fields(dir) {
		switch {
		case i == 0:
			code, err := strconv.Atoi(part)
			if err != nil || code <= 0 || code > 0xffff {
				return nil, fmt.Errorf("bad op code %q", part)
			}
			o.Code = code
		case strings.HasPrefix(part, "fskit="):
			o.FSKit = strings.TrimPrefix(part, "fskit=")
		case strings.HasPrefix(part, "cgofuse="):
			o.Cgofuse = strings.Split(strings.TrimPrefix(part, "cgofuse="), ",")
		default:
			return nil, fmt.Errorf("unknown directive part %q", part)
		}
	}
	spans := map[string]bool{}
	for _, t := range s.Spans {
		spans[t.Name] = true
	}
	for _, fl := range st.Fields.List {
		id, ok := fl.Type.(*ast.Ident)
		if !ok || len(fl.Names) != 1 || fl.Tag == nil {
			return nil, fmt.Errorf("every field needs one name, a plain type and a kfs tag")
		}
		tag, _ := strconv.Unquote(fl.Tag.Value)
		dirn := reflect.StructTag(tag).Get("kfs")
		f := &opField{Name: fl.Names[0].Name, Type: id.Name}
		switch {
		case spans[id.Name]:
			f.Kind, f.Size = "span", 8
		case recs[id.Name] != nil:
			f.Kind, f.Rec = "record", recs[id.Name]
			f.Size = 8 + f.Rec.Size
		case strings.HasSuffix(id.Name, "Mask") && recs[strings.TrimSuffix(id.Name, "Mask")] != nil:
			f.Kind, f.Size = "mask", 8
			f.F = &field{Name: f.Name, Type: id.Name, Basic: "uint64", Width: 8}
		default:
			b := id.Name
			if u, ok := basic[id.Name]; ok {
				b = u
			}
			w, ok := basicWidth[b]
			if !ok {
				return nil, fmt.Errorf("field %s: type %s is no scalar, span, record or mask", f.Name, id.Name)
			}
			f.Kind, f.Size = "scalar", w
			f.F = &field{Name: f.Name, Type: id.Name, Basic: b, Width: w, Signed: b[0] == 'i', Bool: b == "bool"}
		}
		switch dirn {
		case "in":
			o.In = append(o.In, f)
		case "out":
			o.Out = append(o.Out, f)
		default:
			return nil, fmt.Errorf("field %s: tag wants kfs:\"in\" or kfs:\"out\"", f.Name)
		}
	}
	o.InSize = layoutFields(o.In)
	o.OutSize = layoutFields(o.Out)
	return o, nil
}

// layoutFields gives each field a constant offset, 8-byte units first (records,
// spans, masks and 8-byte scalars), then narrower scalars by width, keeping
// schema order within a width; it returns the area's size padded to 8.
func layoutFields(fs []*opField) int {
	sorted := append([]*opField(nil), fs...)
	align := func(f *opField) int {
		if f.Kind == "scalar" {
			return f.Size
		}
		return 8
	}
	sort.SliceStable(sorted, func(i, j int) bool { return align(sorted[i]) > align(sorted[j]) })
	off := 0
	for _, f := range sorted {
		f.Off = off
		off += f.Size
	}
	return (off + 7) &^ 7
}

// The template helpers below write the Go and C expressions for one field.

// GoGet reads the field from the area a (a request or reply area) and the
// variable area v.
func (f *opField) GoGet() string {
	switch f.Kind {
	case "span":
		return fmt.Sprintf("%s(span(a[%d:], v))", f.Type, f.Off)
	case "mask":
		return fmt.Sprintf("%s(binary.LittleEndian.Uint64(a[%d:]))", f.Type, f.Off)
	}
	return f.F.Load("a", strconv.Itoa(f.Off))
}

// GoSet writes a scalar or mask x into the area a.
func (f *opField) GoSet(x string) string {
	if f.Kind == "mask" {
		return fmt.Sprintf("binary.LittleEndian.PutUint64(a[%d:], uint64(%s))", f.Off, x)
	}
	v := x
	if f.F.Bool {
		v = "b2u(" + x + ")"
	}
	if f.F.Width == 1 {
		return fmt.Sprintf("a[%d] = byte(%s)", f.Off, v)
	}
	n := 8 * f.F.Width
	return fmt.Sprintf("binary.LittleEndian.PutUint%d(a[%d:], uint%d(%s))", n, f.Off, n, v)
}

// CType is the field's C declaration.
func (f *opField) CType() string {
	switch f.Kind {
	case "span":
		return "kfs_span " + snake(f.Name)
	case "record":
		return fmt.Sprintf("uint64_t %s_mask;\n\tkfs_%s %s", snake(f.Name), snake(f.Rec.Name), snake(f.Name))
	case "mask":
		return "uint64_t " + snake(f.Name)
	}
	return cScalar(f.F) + " " + snake(f.Name)
}

// CField is the name offsetof checks: the record's mask for a record field.
func (f *opField) CField() string {
	if f.Kind == "record" {
		return snake(f.Name) + "_mask"
	}
	return snake(f.Name)
}

func cScalar(f *field) string {
	switch {
	case f.Bool:
		return "uint8_t"
	case f.Signed:
		return fmt.Sprintf("int%d_t", 8*f.Width)
	}
	return fmt.Sprintf("uint%d_t", 8*f.Width)
}

// snake turns Go names into C names: FromDir -> from_dir, IOSize -> io_size.
func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		upper := r >= 'A' && r <= 'Z'
		if upper && i > 0 {
			prev := rune(s[i-1])
			nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
			if prev >= 'a' && prev <= 'z' || prev >= 'A' && prev <= 'Z' && nextLower {
				b.WriteByte('_')
			}
		}
		if upper {
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}
