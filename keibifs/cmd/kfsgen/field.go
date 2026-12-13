package main

import "fmt"

// The methods below write the Go expressions the templates need for one
// field, so the generated code is straight-line and typed. x names the
// struct value ("a" or "p"), base[off] the byte the field starts at.

// U64 widens the field to uint64.
func (f *field) U64(x string) string {
	if f.Bool {
		return "b2u(" + x + "." + f.Name + ")"
	}
	return "uint64(" + x + "." + f.Name + ")"
}

// FromU64 narrows a uint64 expression to the field's type.
func (f *field) FromU64(u string) string {
	if f.Bool {
		return "(" + u + ") != 0"
	}
	return f.Type + "(" + u + ")"
}

// Raw is the value LEB128 encodes: signed values zigzagged.
func (f *field) Raw(x string) string {
	if f.Signed {
		return "zigzag(int64(" + x + "." + f.Name + "))"
	}
	return f.U64(x)
}

// FromRaw undoes Raw.
func (f *field) FromRaw(u string) string {
	if f.Signed {
		return f.Type + "(unzigzag(" + u + "))"
	}
	return f.FromU64(u)
}

// Put stores the field of x at its width, little-endian.
func (f *field) Put(base, off, x string) string {
	v := x + "." + f.Name
	if f.Bool {
		v = "b2u(" + v + ")"
	}
	if f.Width == 1 {
		return fmt.Sprintf("%s[%s] = byte(%s)", base, off, v)
	}
	n := 8 * f.Width
	return fmt.Sprintf("binary.LittleEndian.PutUint%d(%s[%s:], uint%d(%s))", n, base, off, n, v)
}

// Load reads the field at its width.
func (f *field) Load(base, off string) string {
	n := 8 * f.Width
	v := fmt.Sprintf("binary.LittleEndian.Uint%d(%s[%s:])", n, base, off)
	if f.Width == 1 {
		v = base + "[" + off + "]"
	}
	switch {
	case f.Bool:
		return v + " != 0"
	case f.Signed:
		return fmt.Sprintf("%s(int%d(%s))", f.Type, n, v)
	}
	return f.Type + "(" + v + ")"
}

// MaxLit and MinLit are the extreme values of the field, for tests.
func (f *field) MaxLit() string {
	switch {
	case f.Bool:
		return "true"
	case f.Signed:
		return fmt.Sprintf("%s(math.MaxInt%d)", f.Type, 8*f.Width)
	}
	return fmt.Sprintf("%s(^uint%d(0))", f.Type, 8*f.Width)
}

func (f *field) MinLit() string {
	switch {
	case f.Bool:
		return "false"
	case f.Signed:
		return fmt.Sprintf("%s(math.MinInt%d)", f.Type, 8*f.Width)
	}
	return f.Type + "(0)"
}

type width struct {
	W    int
	Bits uint64
}

// Widths groups the fields by width, narrowest first.
func (r *record) Widths() []width {
	var out []width
	for _, w := range []int{1, 2, 4, 8} {
		var m uint64
		for _, f := range r.Fields {
			if f.Width == w {
				m |= 1 << uint(f.Bit)
			}
		}
		if m != 0 {
			out = append(out, width{w, m})
		}
	}
	return out
}

func (r *record) All() uint64 { return r.all() }
