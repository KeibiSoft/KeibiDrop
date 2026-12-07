// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package proto holds what every part of kdlink agrees on: the error codes and
// exit codes (the same table as KeibiDrop's kd), and the JSON line that --json
// prints.
package proto

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Code classifies a failure. The values and their exit codes match kd's
// agent contract, so one script can branch on both tools the same way.
type Code string

const (
	OK           Code = "ok"
	Internal     Code = "internal"
	NotConnected Code = "not_connected"
	Timeout      Code = "timeout"
	NotFound     Code = "not_found"
	Invalid      Code = "invalid_argument"
	Busy         Code = "busy"
	Refused      Code = "refused"
	Unsupported  Code = "unsupported"
)

var exitCodes = map[Code]int{
	OK: 0, Internal: 1, NotConnected: 2, Timeout: 3, NotFound: 4,
	Invalid: 5, Busy: 6, Refused: 7, Unsupported: 8,
}

// ExitCode is the process exit code for c; an unknown code is internal (1).
func ExitCode(c Code) int {
	if n, ok := exitCodes[c]; ok {
		return n
	}
	return 1
}

// Error is a failure with its code.
type Error struct {
	Code Code
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// Errorf returns an *Error with code c.
func Errorf(c Code, format string, args ...any) error {
	return &Error{Code: c, Msg: fmt.Sprintf(format, args...)}
}

// CodeOf returns the code of err: OK for nil, the *Error's code, else Internal.
func CodeOf(err error) Code {
	if err == nil {
		return OK
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return Internal
}

// WriteLine writes v as one JSON line.
func WriteLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
