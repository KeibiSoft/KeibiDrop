// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package call

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// Check tests arguments against the plain part of a tool's input schema:
// the arguments are one JSON object, every required name is there, no name is
// extra where the schema forbids extra names, and a value has the type its
// property names. It reads no $ref and no combination keyword: the server
// checks the whole schema itself. This check keeps a request that cannot be
// right from reaching the server at all.
func Check(schema, args json.RawMessage) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(args, &obj); err != nil || obj == nil {
		return fmt.Errorf("the arguments are not a JSON object")
	}
	if len(bytes.TrimSpace(schema)) == 0 {
		return nil
	}
	var s struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
		Additional json.RawMessage            `json:"additionalProperties"`
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		return nil // a schema this check cannot read is the server's to apply
	}
	for _, name := range s.Required {
		if _, ok := obj[name]; !ok {
			return fmt.Errorf("the argument %q is required", name)
		}
	}
	names := make([]string, 0, len(obj))
	for name := range obj {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		prop, known := s.Properties[name]
		if !known {
			if string(bytes.TrimSpace(s.Additional)) == "false" {
				return fmt.Errorf("the tool has no argument named %q", name)
			}
			continue
		}
		if want := Types(prop); len(want) > 0 && !slices.Contains(want, kind(obj[name], want)) {
			return fmt.Errorf("the argument %q must be %s", name, strings.Join(want, " or "))
		}
	}
	return nil
}

// Types returns the type names a property schema gives with its type keyword:
// none when it gives none, or gives something this package does not read.
func Types(prop json.RawMessage) []string {
	var p struct {
		Type json.RawMessage `json:"type"`
	}
	if json.Unmarshal(prop, &p) != nil || len(p.Type) == 0 {
		return nil
	}
	var one string
	if json.Unmarshal(p.Type, &one) == nil {
		return []string{one}
	}
	var many []string
	if json.Unmarshal(p.Type, &many) == nil {
		return many
	}
	return nil
}

// kind names the JSON type of v. A whole number is "integer" when the schema
// asks for one, else "number".
func kind(v json.RawMessage, want []string) string {
	v = bytes.TrimSpace(v)
	if len(v) == 0 {
		return ""
	}
	switch v[0] {
	case '"':
		return "string"
	case '{':
		return "object"
	case '[':
		return "array"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	}
	var f float64
	if json.Unmarshal(v, &f) != nil {
		return ""
	}
	if slices.Contains(want, "integer") && f == math.Trunc(f) && !math.IsInf(f, 0) {
		return "integer"
	}
	return "number"
}
