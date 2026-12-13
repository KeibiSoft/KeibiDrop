// Command kfsgen generates the Go side of every record in the schema package
// (types, masks, encodings, tests, benchmarks) and the C slot layout for the
// FSKit module. Each record needs a hand-written <record>Corpus in its tests.
//
//	go run ./cmd/kfsgen -schema schema -out wire -c fskit/gen/kfs_wire.h
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	dir := flag.String("schema", "schema", "schema package directory")
	out := flag.String("out", "wire", "output package directory")
	html := flag.String("html", "", "page whose <!-- kfsgen:Record --> and <!-- kfsgen:ops --> sections get the tables")
	cheader := flag.String("c", "", "C header with the slot layout, for the FSKit module")
	flag.Parse()
	if err := run(*dir, *out, *html, *cheader); err != nil {
		fmt.Fprintln(os.Stderr, "kfsgen:", err)
		os.Exit(1)
	}
}

func run(dir, out, html, cheader string) error {
	s, err := parse(dir)
	if err != nil {
		return err
	}
	s.Pkg = filepath.Base(out)
	files := map[string][]byte{}
	if files["kfs_gen.go"], err = render("common", commonTmpl, s); err != nil {
		return err
	}
	for _, r := range s.Records {
		data := struct {
			Source, Pkg string
			R           *record
		}{s.Source, s.Pkg, r}
		base := strings.ToLower(r.Name)
		tmpls := map[string]string{base + "_gen.go": recordTmpl, base + "_gen_test.go": testTmpl}
		if !r.FixedOnly {
			tmpls[base+"_bench_gen_test.go"] = benchTmpl
		}
		for name, text := range tmpls {
			if files[name], err = render(name, text, data); err != nil {
				return err
			}
		}
	}
	if len(s.Ops) > 0 {
		rel := ""
		if cheader != "" {
			if rel, err = filepath.Rel(out, cheader); err != nil {
				return err
			}
		}
		data := struct {
			*schema
			CHeader string
		}{s, rel}
		if files["ops_gen.go"], err = render("ops", opsTmpl, data); err != nil {
			return err
		}
		if files["ops_gen_test.go"], err = render("ops_test", opsTestTmpl, data); err != nil {
			return err
		}
		if cheader != "" {
			c, err := renderText("c", cTmpl, s)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(cheader), 0o755); err != nil {
				return err
			}
			if err := ioutil.WriteFile(cheader, c, 0o644); err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	for name, b := range files {
		if err := ioutil.WriteFile(filepath.Join(out, name), b, 0o644); err != nil {
			return err
		}
	}
	if html == "" {
		return nil
	}
	page, err := ioutil.ReadFile(html)
	if err != nil {
		return err
	}
	for _, r := range s.Records {
		if r.FixedOnly {
			continue
		}
		table, err := renderText("html", htmlTmpl, struct{ R *record }{r})
		if err != nil {
			return err
		}
		begin, end := []byte("<!-- kfsgen:"+r.Name+" -->"), []byte("<!-- /kfsgen:"+r.Name+" -->")
		i, j := bytes.Index(page, begin), bytes.Index(page, end)
		if i < 0 || j < i {
			fmt.Fprintf(os.Stderr, "kfsgen: %s has no %s section\n", html, r.Name)
			continue
		}
		page = append(page[:i+len(begin)], append(append([]byte("\n"), table...), page[j:]...)...)
	}
	if len(s.Ops) > 0 {
		table, err := renderText("opshtml", opsHTMLTmpl, s)
		if err != nil {
			return err
		}
		begin, end := []byte("<!-- kfsgen:ops -->"), []byte("<!-- /kfsgen:ops -->")
		if i, j := bytes.Index(page, begin), bytes.Index(page, end); i >= 0 && j > i {
			page = append(page[:i+len(begin)], append(append([]byte("\n"), table...), page[j:]...)...)
		}
	}
	return ioutil.WriteFile(html, page, 0o644)
}

// renderText executes a template that is not Go source.
func renderText(name, text string, data interface{}) ([]byte, error) {
	var buf bytes.Buffer
	t, err := newTemplate(name, text)
	if err != nil {
		return nil, err
	}
	err = t.Execute(&buf, data)
	return buf.Bytes(), err
}
