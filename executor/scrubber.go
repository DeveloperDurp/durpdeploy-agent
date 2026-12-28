package executor

import (
	"errors"
	"os"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// commonSecretPatterns match well-known credential formats that show up in
// deploy logs even when they were never registered as a secret variable
// (e.g. a script echoes a token it fetched at runtime).
var commonSecretPatterns = []string{
	`Bearer\s+[A-Za-z0-9._~+/-]+=*`,
	`ghp_[A-Za-z0-9]{36,}`,
	`AKIA[0-9A-Z]{16}`,
	`xox[bap]-[A-Za-z0-9-]+`,
	`(?i:\b(password|token|key)\s*=\s*[^\s"']+)`,
}

// Scrubber redacts known secret values and common credential patterns from
// arbitrary text. Redaction is best-effort for unregistered credentials.
type Scrubber struct {
	prog    *scrubProgram
	maskAll bool
}

type scrubProgram struct {
	*syntax.Prog
	byRune map[rune][]uint32
	other  []uint32
	seen   sync.Pool
}

// NewScrubber adds literal secrets to the configured credential patterns.
// Empty secrets are ignored.
func NewScrubber(secrets []string) *Scrubber {
	scrubber, err := NewScrubberWithPatterns(secrets, os.Getenv("DURPDEPLOY_EXTRA_SCRUB_PATTERNS"))
	if err != nil {
		// The legacy signature cannot report invalid patterns. Redact all output.
		return &Scrubber{maskAll: true}
	}
	return scrubber
}

// NewScrubberWithPatterns keeps built-in and literal-secret redaction while
// adding captured comma-separated patterns. Errors never include their input.
func NewScrubberWithPatterns(secrets []string, extra string) (*Scrubber, error) {
	patterns, err := scrubPatterns(extra)
	if err != nil {
		return nil, err
	}
	parts := append(scrubLiterals(secrets), patterns...)
	// Match the same Go regular expression, including across newlines.
	re, err := syntax.Parse("(?s)(?:"+strings.Join(parts, "|")+")", syntax.Perl)
	if err != nil {
		return nil, errors.New("invalid log scrub patterns")
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return nil, errors.New("invalid log scrub patterns")
	}
	return &Scrubber{prog: newScrubProgram(prog)}, nil
}

// Index leading literals once instead of walking every alternative at every
// character. Assertions and other starts still run in the original context.
func newScrubProgram(prog *syntax.Prog) *scrubProgram {
	p := &scrubProgram{Prog: prog, byRune: make(map[rune][]uint32)}
	n := len(prog.Inst)
	p.seen.New = func() any {
		seen := make([]int, n)
		return &seen
	}
	visited := make([]bool, n)
	pending := []uint32{uint32(prog.Start)}
	for len(pending) > 0 {
		pc := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[pc] {
			continue
		}
		visited[pc] = true
		inst := &prog.Inst[pc]
		switch inst.Op {
		case syntax.InstAlt:
			pending = append(pending, inst.Out, inst.Arg)
		case syntax.InstRune1:
			r := inst.Rune[0]
			p.byRune[r] = append(p.byRune[r], inst.Out)
		default:
			p.other = append(p.other, pc)
		}
	}
	return p
}

func scrubPatterns(extra string) ([]string, error) {
	patterns := append([]string(nil), commonSecretPatterns...)
	for _, pattern := range strings.Split(extra, ",") {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return nil, errors.New("invalid extra scrub pattern")
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

func scrubLiterals(secrets []string) []string {
	literals := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s == "" {
			continue
		}
		literals = append(literals, regexp.QuoteMeta(s))
		// Logs can arrive one line at a time. Protect each non-empty component
		// of a multiline secret as well as the complete value.
		if strings.Contains(s, "\n") {
			for _, line := range strings.Split(s, "\n") {
				if line != "" {
					literals = append(literals, regexp.QuoteMeta(line))
				}
			}
		}
	}
	return literals
}

type scrubSpan struct{ start, end int }

// Matches arrive in end order. A new match can bridge several earlier
// matches, but each span is popped at most once. Keep adjacent matches distinct.
func mergeMatch(spans []scrubSpan, start, end int) []scrubSpan {
	for len(spans) > 0 {
		prev := spans[len(spans)-1]
		if prev.end <= start && prev.start < start {
			break
		}
		start = min(start, prev.start)
		spans = spans[:len(spans)-1]
	}
	return append(spans, scrubSpan{start, end})
}

// Scrub replaces the union of overlapping matches with "[REDACTED]".
// A nil or zero-value Scrubber is a no-op.
func (s *Scrubber) Scrub(text string) string {
	if s == nil {
		return text
	}
	if s.maskAll && text != "" {
		return "[REDACTED]"
	}
	if s.prog == nil {
		return text
	}
	spans := s.prog.matches(text)
	if len(spans) == 0 {
		return text
	}
	var out strings.Builder
	last := 0
	for _, span := range spans {
		out.WriteString(text[last:span.start])
		out.WriteString("[REDACTED]")
		last = span.end
	}
	out.WriteString(text[last:])
	return out.String()
}

// regexp.FindAll skips starts inside a previous match. Instead, advance the
// compiled expression from every start together, oldest first. At a given
// offset, two paths at the same instruction have identical possible endings.
// Only the earlier start matters for coverage, so each instruction runs at
// most once per rune, even for long runs of self-overlapping matches.
func (p *scrubProgram) matches(text string) []scrubSpan {
	type thread struct {
		pc    uint32
		start int
	}
	current, next := make([]thread, 0, 8), make([]thread, 0, 8)
	var spans []scrubSpan
	scratch := p.seen.Get().(*[]int)
	seen := *scratch
	clear(seen)
	before := rune(-1)
	for pos := 0; ; {
		r, size := utf8.DecodeRuneInString(text[pos:])
		if size == 0 {
			r = -1
		}
		for _, pc := range p.other {
			current = append(current, thread{pc, pos})
		}
		slices.Reverse(current) // Pop the earliest starts first.
		for len(current) > 0 {
			t := current[len(current)-1]
			current = current[:len(current)-1]
			if seen[t.pc] == pos+1 {
				continue
			}
			seen[t.pc] = pos + 1
			inst := &p.Inst[t.pc]
			var consumes bool
			switch inst.Op {
			case syntax.InstAlt, syntax.InstAltMatch:
				current = append(current, thread{inst.Out, t.start}, thread{inst.Arg, t.start})
			case syntax.InstNop, syntax.InstCapture:
				current = append(current, thread{inst.Out, t.start})
			case syntax.InstEmptyWidth:
				if inst.MatchEmptyWidth(before, r) {
					current = append(current, thread{inst.Out, t.start})
				}
			case syntax.InstMatch:
				spans = mergeMatch(spans, t.start, pos)
			case syntax.InstRune:
				consumes = inst.MatchRune(r)
			case syntax.InstRune1:
				consumes = r == inst.Rune[0]
			case syntax.InstRuneAny:
				consumes = true
			case syntax.InstRuneAnyNotNL:
				consumes = r != '\n'
			}
			if consumes {
				next = append(next, thread{inst.Out, t.start})
			}
		}
		if size == 0 {
			p.seen.Put(scratch)
			return spans
		}
		for _, pc := range p.byRune[r] {
			next = append(next, thread{pc, pos})
		}
		current, next = next, current
		pos += size
		before = r
	}
}
