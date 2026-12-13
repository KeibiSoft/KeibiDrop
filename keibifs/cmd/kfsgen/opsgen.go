package main

import (
	"sort"
	"strings"
)

// byOff returns fields in offset order, the order of a C struct.
func byOff(fs []*opField) []*opField {
	out := append([]*opField(nil), fs...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Off < out[j].Off })
	return out
}

func spanNames(fs []*opField) string {
	var n []string
	for _, f := range fs {
		if f.Kind == "span" {
			n = append(n, f.Name)
		}
	}
	return strings.Join(n, ", ")
}

func (s *schema) ReqSize() int  { return maxSize(s.Ops, true) }
func (s *schema) RespSize() int { return maxSize(s.Ops, false) }

func maxSize(ops []*op, in bool) int {
	m := 8
	for _, o := range ops {
		n := o.OutSize
		if in {
			n = o.InSize
		}
		if n > m {
			m = n
		}
	}
	return m
}

const opsTmpl = header + `package {{.Pkg}}

import (
	"encoding/binary"
	"strconv"
	"unsafe"
)

// Op is an operation code: what the request in a slot asks for.
type Op uint16

// One code per FSKit callback.
const (
{{- range .Ops}}
	Op{{.Name}} Op = {{.Code}}
{{- end}}
)

// String is the operation's name.
func (o Op) String() string {
	switch o {
{{- range .Ops}}
	case Op{{.Name}}:
		return "{{.Name}}"
{{- end}}
	}
	return "Op(" + strconv.Itoa(int(o)) + ")"
}

// ReqSize and RespSize are the sizes of a slot's request and reply areas: the
// largest fixed part of any operation's request and reply.
const (
	ReqSize  = {{.ReqSize}}
	RespSize = {{.RespSize}}
)

// ReqArea and RespArea hold one request or reply, every field at a constant
// offset; variable parts are spans into the slot's variable area.
type (
	ReqArea  [ReqSize]byte
	RespArea [RespSize]byte
)

// span returns the bytes of v named by the offset and length at a[0:8].
func span(a []byte, v []byte) []byte {
	off, n := binary.LittleEndian.Uint32(a), binary.LittleEndian.Uint32(a[4:])
	return v[off : off+n : off+n]
}

// putSpan records b at a[0:8] as an offset and a length into v. Bytes that
// already lie in v, such as a buffer taken with Reserve and filled in place,
// are not copied; other bytes are copied to v[*used:].
func putSpan(a []byte, v []byte, used *int, b []byte) {
	off, inside := offsetIn(v, b)
	if !inside {
		off = *used
		*used += copy(v[off:], b)
	}
	binary.LittleEndian.PutUint32(a, uint32(off))
	binary.LittleEndian.PutUint32(a[4:], uint32(len(b)))
}

func offsetIn(v, b []byte) (int, bool) {
	if len(b) == 0 || len(v) == 0 {
		return 0, false
	}
	base, p := uintptr(unsafe.Pointer(&v[0])), uintptr(unsafe.Pointer(&b[0]))
	if p < base || p+uintptr(len(b)) > base+uintptr(len(v)) {
		return 0, false
	}
	return int(p - base), true
}

// Reserve returns n bytes of v from *used on, for a reply to fill in place.
func Reserve(v []byte, used *int, n int) []byte {
	b := v[*used : *used+n : *used+n]
	*used += n
	return b
}
{{range .Ops}}
{{comment .Doc}}
type {{.Name}}In struct {
{{- range .In}}
	{{.Name}} {{.Type}}
	{{- if eq .Kind "record"}}
	{{.Name}}Mask {{.Rec.Name}}Mask
	{{- end}}
{{- end}}
}

// {{.Name}}Out is the reply of {{.Name}}.
type {{.Name}}Out struct {
{{- range .Out}}
	{{.Name}} {{.Type}}
	{{- if eq .Kind "record"}}
	{{.Name}}Mask {{.Rec.Name}}Mask
	{{- end}}
{{- end}}
}

// Decode reads the request; spans alias v.
func (m *{{.Name}}In) Decode(a *ReqArea, v []byte) {
{{- range .In}}{{template "dec" .}}{{end}}
}

// Encode writes the request; spans not already in v are copied to v[*used:].
func (m *{{.Name}}In) Encode(a *ReqArea, v []byte, used *int) {
{{- range .In}}{{template "enc" .}}{{end}}
}

// Decode reads the reply; spans alias v.
func (m *{{.Name}}Out) Decode(a *RespArea, v []byte) {
{{- range .Out}}{{template "dec" .}}{{end}}
}

// Encode writes the reply; spans not already in v are copied to v[*used:].
func (m *{{.Name}}Out) Encode(a *RespArea, v []byte, used *int) {
{{- range .Out}}{{template "enc" .}}{{end}}
}
{{end}}
{{- define "dec"}}
{{- if eq .Kind "record"}}
	m.{{.Name}}Mask = {{.Rec.Name}}Mask(binary.LittleEndian.Uint64(a[{{.Off}}:]))
	m.{{.Name}}.DecodeFixed(a[{{.Off}}+8:], m.{{.Name}}Mask)
{{- else}}
	m.{{.Name}} = {{.GoGet}}
{{- end}}
{{- end}}
{{- define "enc"}}
{{- if eq .Kind "record"}}
	binary.LittleEndian.PutUint64(a[{{.Off}}:], uint64(m.{{.Name}}Mask))
	m.{{.Name}}.EncodeFixed(a[{{.Off}}+8:], m.{{.Name}}Mask)
{{- else if eq .Kind "span"}}
	putSpan(a[{{.Off}}:], v, used, m.{{.Name}})
{{- else}}
	{{.GoSet (printf "m.%s" .Name)}}
{{- end}}
{{- end}}`

const opsTestTmpl = header + `package {{.Pkg}}

import (
	"math"
	"os/exec"
	"reflect"
	"testing"
)

var _ = math.MaxInt64

// Every operation's request and reply survive Encode then Decode, with
// spans copied in and spans filled in place.
func TestOpsRoundTrip(t *testing.T) {
	v := make([]byte, 1<<16)
{{- range .Ops}}{{$o := .}}
	{
		var used int
		var in, gotIn {{.Name}}In
		var a ReqArea
		{{- range .In}}{{template "fill" (field "in" .)}}{{end}}
		in.Encode(&a, v, &used)
		gotIn.Decode(&a, v)
		if !reflect.DeepEqual(in, gotIn) {
			t.Errorf("{{.Name}}In: %+v -> %+v", in, gotIn)
		}
		var out, gotOut {{.Name}}Out
		var b RespArea
		{{- range .Out}}{{template "fill" (field "out" .)}}{{end}}
		out.Encode(&b, v, &used)
		gotOut.Decode(&b, v)
		if !reflect.DeepEqual(out, gotOut) {
			t.Errorf("{{.Name}}Out: %+v -> %+v", out, gotOut)
		}
	}
{{- end}}
}

// A reply buffer taken with Reserve and filled in place is not copied.
func TestSpanInPlace(t *testing.T) {
	v := make([]byte, 4096)
	used := 100
	buf := Reserve(v, &used, 10)
	copy(buf, "0123456789")
	var a RespArea
	before := used
	putSpan(a[:], v, &used, buf[:7])
	if used != before || string(span(a[:], v)) != "0123456" {
		t.Fatalf("in place: used %d -> %d, span %q", before, used, span(a[:], v))
	}
}
{{if .CHeader}}
// The C header's asserts restate every offset above; it must compile.
func TestCHeader(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	// "-" reads stdin, which exec connects to the null device on every OS.
	out, err := exec.Command(cc, "-fsyntax-only", "-std=c11", "-Wall", "-Werror", "-include", "{{.CHeader}}", "-x", "c", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
{{end}}
{{- define "fill"}}
		{{fill .}}
{{- end}}`

const cTmpl = `// Code generated by kfsgen from {{.Source}}. DO NOT EDIT.
//
// The slot layout the FSKit module and the Go core share: each record's fixed
// layout and each operation's request and reply, at the offsets of the Go
// code in wire/. The asserts fail to compile if any offset differs.
#pragma once
#include <stddef.h>
#include <stdint.h>

_Static_assert(__BYTE_ORDER__ == __ORDER_LITTLE_ENDIAN__, "the layout is little-endian");

// kfs_span names bytes of a slot's variable area.
typedef struct {
	uint32_t off, len;
} kfs_span;
{{range .Records}}{{$r := .}}
// {{.Name}}: fixed layout, every field at its own offset.
typedef struct {
{{- range .Fixed}}
	{{cscalar .}} {{snake .Name}};
{{- end}}
} kfs_{{snake .Name}};
_Static_assert(sizeof(kfs_{{snake .Name}}) == {{.Size}}, "kfs_{{snake .Name}} size");
{{- range .Fixed}}
_Static_assert(offsetof(kfs_{{snake $r.Name}}, {{snake .Name}}) == {{.Off}}, "kfs_{{snake $r.Name}}.{{snake .Name}}");
{{- end}}
{{range .Fields}}#define KFS_{{upper (snake $r.Name)}}_{{upper (snake .Name)}} (1ull << {{.Bit}})
{{end}}{{range .Masks}}#define KFS_{{upper (snake .Name)}} {{hex .Bits}}ull
{{end}}{{end}}
enum kfs_op {
{{- range .Ops}}
	KFS_OP_{{upper (snake .Name)}} = {{.Code}},
{{- end}}
};

#define KFS_REQ_SIZE {{.ReqSize}}
#define KFS_RESP_SIZE {{.RespSize}}
{{range .Ops}}{{$o := .}}
// {{.Name}}: {{.FSKit}}
{{- if .In}}
typedef struct {
{{- range byOff .In}}
	{{.CType}};
{{- end}}
} kfs_{{snake .Name}}_in;
_Static_assert(sizeof(kfs_{{snake .Name}}_in) <= KFS_REQ_SIZE, "kfs_{{snake .Name}}_in size");
{{- range .In}}
_Static_assert(offsetof(kfs_{{snake $o.Name}}_in, {{.CField}}) == {{.Off}}, "kfs_{{snake $o.Name}}_in.{{.CField}}");
{{- end}}
{{- end}}
{{- if .Out}}
typedef struct {
{{- range byOff .Out}}
	{{.CType}};
{{- end}}
} kfs_{{snake .Name}}_out;
_Static_assert(sizeof(kfs_{{snake .Name}}_out) <= KFS_RESP_SIZE, "kfs_{{snake .Name}}_out size");
{{- range .Out}}
_Static_assert(offsetof(kfs_{{snake $o.Name}}_out, {{.CField}}) == {{.Off}}, "kfs_{{snake $o.Name}}_out.{{.CField}}");
{{- end}}
{{- end}}
{{end}}`

// opsHTMLTmpl is the operation table for docs/index.html.
const opsHTMLTmpl = `<table>
<tr><th>code</th><th>operation</th><th>FSKit callback</th><th>cgofuse calls</th><th>request bytes</th><th>reply bytes</th><th>variable parts</th></tr>
{{- range .Ops}}
<tr><td>{{.Code}}</td><td>{{.Name}}</td><td><code>{{.FSKit}}</code></td><td>{{join .Cgofuse ", "}}</td><td>{{.InSize}}</td><td>{{.OutSize}}</td><td>{{spans .In}}{{if and (spans .In) (spans .Out)}}; {{end}}{{spans .Out}}</td></tr>
{{- end}}
</table>
`

// prefixed is a field with the variable it belongs to, for fill.
type prefixed struct {
	P string
	F *opField
}

// fillStmt sets one field of a request or reply to a test value.
func fillStmt(x prefixed) string {
	f, n := x.F, x.P+"."+x.F.Name
	switch f.Kind {
	case "record":
		r := f.Rec.Name
		return n + " = " + strings.ToLower(r[:1]) + r[1:] + "Edges()[0]\n\t\t" + n + "Mask = " + r + "All"
	case "span":
		return n + " = " + f.Type + "(\"" + f.Name + " bytes\")"
	case "mask":
		return n + " = ^" + f.Type + "(0)"
	}
	return n + " = " + f.F.MaxLit()
}
