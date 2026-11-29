// Copyright 2011 The Go Authors.  All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package regexp implements regular expression search tuned for
// use in grep-like programs.
package regexp

import (
	"errors"
	"regexp/syntax"
)

// maxProgInsts bounds the byte program an expression may compile to.
//
// Each Unicode class expands to one instruction per UTF-8 byte range, so a
// short bounded repetition of a broad class reaches millions of instructions
// (\pL{1000} is 3.2 million) and costs hundreds of MiB to build. Matching
// also steps every live instruction for each new DFA state. 50,000 holds
// .{1000} (19,000) and \pL{15} (48,000); one \pL is 3,200.
const maxProgInsts = 50_000

// ErrProgramTooLarge is returned by Compile for an expression whose byte
// program exceeds maxProgInsts instructions.
var ErrProgramTooLarge = errors.New("regexp: expression compiles to too large a program")

func bug() {
	panic("codesearch/regexp: internal error")
}

// Regexp is the representation of a compiled regular expression.
// A Regexp is NOT SAFE for concurrent use by multiple goroutines.
type Regexp struct {
	Syntax *syntax.Regexp
	expr   string // original expression
	m      matcher
}

// String returns the source text used to compile the regular expression.
func (re *Regexp) String() string {
	return re.expr
}

// Compile parses a regular expression and returns, if successful,
// a Regexp object that can be used to match against lines of text.
func Compile(expr string) (*Regexp, error) {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, err
	}
	sre := re.Simplify()
	prog, err := syntax.Compile(sre)
	if err != nil {
		return nil, err
	}
	if err := toByteProg(prog); err != nil {
		return nil, err
	}
	r := &Regexp{
		Syntax: re,
		expr:   expr,
	}
	r.m.init(prog)
	return r, nil
}

// Clone returns a Regexp that shares r's compiled program but has its own
// matcher state, so that each goroutine can match with its own clone without
// compiling the expression again.
func (r *Regexp) Clone() *Regexp {
	c := &Regexp{
		Syntax: r.Syntax,
		expr:   r.expr,
	}
	c.m.init(r.m.prog)
	return c
}

func (r *Regexp) Match(b []byte, beginText, endText bool) (end int) {
	return r.m.match(b, beginText, endText)
}

func (r *Regexp) MatchString(s string, beginText, endText bool) (end int) {
	return r.m.matchString(s, beginText, endText)
}
