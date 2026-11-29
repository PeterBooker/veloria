package regexp

import (
	"bytes"
	"errors"
	stdregexp "regexp"
	"slices"
	"strings"
	"testing"
)

// A short bounded repetition of a broad Unicode class expands to millions of
// byte instructions (\pL{1000} to 3.2 million, about 655 MiB to build), so
// Compile must refuse it, while ordinary terms keep compiling.
func TestCompileRejectsLargeProgram(t *testing.T) {
	for _, expr := range []string{
		`(?i)(?m)\pL{1000}`,
		`(?m)\pL{1000}`,
		`(?i)(?m)` + strings.Repeat(`\pL{1000}`, 28),
		`(?m)\p{Han}{1000}`,
	} {
		if _, err := Compile(expr); !errors.Is(err, ErrProgramTooLarge) {
			t.Fatalf("Compile(%.40q): got error %v, want ErrProgramTooLarge", expr, err)
		}
	}

	for _, expr := range []string{
		`(?i)(?m)function\s+\w+\(`,
		`(?i)(?m).{1000}`,
		`(?i)(?m).{0,1000}`,
		`(?i)(?m)\pL+`,
		`(?i)(?m)\pL{15}`,
		`(?i)(?m)[α-ω]{1000}`,
	} {
		re, err := Compile(expr)
		if err != nil {
			t.Fatalf("Compile(%q): %v", expr, err)
		}
		if n := len(re.m.prog.Inst); n > maxProgInsts {
			t.Fatalf("Compile(%q) built %d instructions, over the %d limit", expr, n, maxProgInsts)
		}
	}
}

// Building a state used to build the state after '\n' too, and so on along
// every '\n' the expression can consume, each holding the threads of all the
// earlier ones. That made Compile quadratic: \s{1000} repeated ten times took
// 12 s and 3.3 GiB. Only the start states should be built up front.
func TestCompileBuildsOnlyStartStates(t *testing.T) {
	for _, expr := range []string{
		`(?m)` + strings.Repeat(`\n{1000}`, 5),
		`(?i)(?m).{1000}`,
	} {
		re, err := Compile(expr)
		if err != nil {
			t.Fatalf("Compile(%.40q): %v", expr, err)
		}
		if n := len(re.m.dstate); n > 2 {
			t.Fatalf("Compile(%.40q) cached %d DFA states, want at most the 2 start states", expr, n)
		}
	}
}

// matchingLines returns the 1-based numbers of the lines of buf that re
// matches, found the way index.grepData finds them.
func matchingLines(re *Regexp, buf []byte) []int {
	var (
		lines     []int
		lineno    = 1
		start     = 0
		beginText = true
	)
	for start < len(buf) {
		end := re.Match(buf[start:], beginText, true)
		beginText = false
		if end < 0 {
			break
		}
		end += start
		lineStart := bytes.LastIndexByte(buf[start:end], '\n') + 1 + start
		lineno += countNL(buf[start:lineStart])
		lines = append(lines, lineno)
		lineno++
		start = min(end+1, len(buf))
	}
	return lines
}

// A clone shares the compiled program but not the DFA state cache, and
// matches exactly the lines the original and the standard library match,
// including terms anchored at the end of a line.
func TestCloneSharesProgram(t *testing.T) {
	buf := variedText(16 << 10)

	for _, term := range []string{`;$`, `^[a-z]+=`, `\)$`, `e.{20};`, `\bab`} {
		ref := stdregexp.MustCompile(`(?i)(?m)` + term)
		var want []int
		for i, line := range bytes.Split(buf, nl) {
			if ref.Match(line) {
				want = append(want, i+1)
			}
		}
		if len(want) == 0 {
			t.Fatalf("%q: test input has no matching line", term)
		}

		re, err := Compile(`(?i)(?m)` + term)
		if err != nil {
			t.Fatal(err)
		}
		c := re.Clone()
		if c.m.prog != re.m.prog {
			t.Fatalf("%q: clone compiled its own program", term)
		}
		if c.String() != re.String() || c.Syntax != re.Syntax {
			t.Fatalf("%q: clone does not carry the original expression", term)
		}

		states := len(re.m.dstate)
		if got := matchingLines(c, buf); !slices.Equal(got, want) {
			t.Fatalf("%q: clone matched lines %v, want %v", term, got, want)
		}
		if len(re.m.dstate) != states {
			t.Fatalf("%q: matching with the clone changed the original's state cache", term)
		}
		if got := matchingLines(re, buf); !slices.Equal(got, want) {
			t.Fatalf("%q: original matched lines %v, want %v", term, got, want)
		}
	}
}
