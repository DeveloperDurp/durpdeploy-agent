package executor

import (
	"strings"
	"testing"
)

func TestScrubberOverlap(t *testing.T) {
	for _, tc := range []struct {
		name               string
		secrets            []string
		extra, input, want string
	}{
		{"assignment", []string{"first last"}, "", "ok password=first last end", "ok [REDACTED] end"},
		{"embedded", []string{"first last"}, "", "ok key=prefixfirst last end", "ok [REDACTED] end"},
		{"builtins", nil, "", "key=Bearer abc.123 tail", "[REDACTED] tail"},
		{"literal first", []string{"intro password"}, "", "intro password=more done", "[REDACTED] done"},
		{"custom first", []string{"first last"}, `code:\w+`, "code:first last tail", "[REDACTED] tail"},
		{"custom chain", []string{"πabc"}, `bcde,def|defgh`, "πabcdefgh!", "[REDACTED]!"},
		{"same rule", nil, `a.a`, "abaca", "[REDACTED]"},
		{"self overlap", []string{"aba"}, "", "ababa!", "[REDACTED]!"},
		{"adjacent", []string{"ab"}, "", "abab", "[REDACTED][REDACTED]"},
		{"boundaries", []string{"xy"}, `^y.*,\by.*`, "xyabc", "[REDACTED]abc"},
		{"multiline", []string{"first last\nnext"}, "", "key=first last\nnext!", "[REDACTED]!"},
		{"anchored", []string{"start"}, `(?m)^a(b*)c$`, "start\nabbbc\nz", "[REDACTED]\n[REDACTED]\nz"},
		{"empty loop", nil, `(?:a?)*b`, "zaab!", "z[REDACTED]!"},
		{"across lines", nil, `a.b`, "a\nb!", "[REDACTED]!"},
		{"line only", nil, `(?-s:a.b)`, "a\nb!", "a\nb!"},
		{"empty", []string{""}, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewScrubberWithPatterns(tc.secrets, tc.extra)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Scrub(tc.input); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScrubberZeroValue(t *testing.T) {
	for _, s := range []*Scrubber{nil, {}} {
		if got := s.Scrub("key=example"); got != "key=example" {
			t.Fatal("uninitialized scrubber changed text")
		}
	}
}

func TestFragmentedOverlappingSecrets(t *testing.T) {
	s, err := NewScrubberWithPatterns([]string{"first last\nsecond half"}, `code:\w+`)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	w := newRedactingWriter(s, func(line string) error {
		lines = append(lines, line)
		return nil
	})
	for _, chunk := range []string{"key=prefixfi", "rst la", "st\ncode:sec", "ond half"} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(lines, "\n"); got != "[REDACTED]\n[REDACTED]" {
		t.Fatalf("got %q", got)
	}
}

func BenchmarkScrubberOverlap(b *testing.B) {
	s, err := NewScrubberWithPatterns([]string{"first last", "aaa"}, "a+z?")
	if err != nil {
		b.Fatal(err)
	}
	for name, line := range map[string]string{
		"plain":      "deploy step 42 complete",
		"assignment": "ok password=first last end",
		"dense64K":   strings.Repeat("a", 1<<16),
		"dense1M":    strings.Repeat("a", maxLogLineBytes),
		"plain1M":    strings.Repeat("x", maxLogLineBytes),
	} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(line)))
			for b.Loop() {
				s.Scrub(line)
			}
		})
	}
}
