package executor

import (
	"strings"
	"testing"
)

func TestRedactingWriter_redacts_multiline_secrets_in_whole_and_fragmented_writes(
	t *testing.T,
) {
	for _, chunks := range [][]string{
		{"BEGIN\nprivate-material\nEND\n"},
		{"BEGIN\nprivate-", "material\nEND\n"},
	} {
		got := captureRedactedLogs(t, "BEGIN\nprivate-material\nEND", chunks...)
		if got != "[REDACTED]\n[REDACTED]\n[REDACTED]" {
			t.Fatalf("multiline secret leaked: %q", got)
		}
	}
}

func TestRedactingWriter_redacts_secrets_across_writes(t *testing.T) {
	got := captureRedactedLogs(t, "private-value", "first private-", "value\nsecond\ntail")
	if got != "first [REDACTED]\nsecond\ntail" {
		t.Fatalf("logs: %q", got)
	}
}

func captureRedactedLogs(t *testing.T, secret string, chunks ...string) string {
	t.Helper()
	var logs []string
	writer := newRedactingWriter(
		NewScrubber([]string{secret}),
		func(line string) error {
			logs = append(logs, line)
			return nil
		},
	)
	for _, chunk := range chunks {
		if _, err := writer.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.flush(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(logs, "\n")
}
