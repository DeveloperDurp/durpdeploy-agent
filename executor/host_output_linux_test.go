package executor

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestHostOutputSharesRedactedStream(t *testing.T) {
	job := NewJob(JobConfig{
		ScriptBody: `for ((i=0; i<80; i++)); do
			printf 'out %d password=first last\n' "$i"
			printf 'err %d first last\n' "$i" >&2
		done
		printf 'tail first ' >&2
		printf last`,
		Secrets: []string{"first last"},
	})
	var lines []string
	err := newExecutorForTest(t).Execute(t.Context(), job, NewCallbacks(CallbacksConfig{
		WriteLog: func(line string) error {
			lines = append(lines, line)
			return nil
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 162 || !strings.HasPrefix(lines[0], "Execution location:") || lines[161] != "tail [REDACTED]" {
		t.Fatalf("unexpected host output (%d lines)", len(lines))
	}
	for i := range 80 {
		if lines[2*i+1] != fmt.Sprintf("out %d [REDACTED]", i) || lines[2*i+2] != fmt.Sprintf("err %d [REDACTED]", i) {
			t.Fatalf("corrupt or unredacted pair %d", i)
		}
	}
}

func TestHostOutputLimitDiscardsPartialLine(t *testing.T) {
	job := NewJob(JobConfig{
		ScriptBody: `printf '%1048576s' ''; printf 'x\n' >&2`,
		MaxRetries: 1,
	})
	calls := 0
	runner := newExecutorForTest(t)
	runner.deadlineGrace = func() {}
	err := runner.Execute(t.Context(), job, NewCallbacks(CallbacksConfig{
		WriteLog: func(string) error { calls++; return nil },
	}))
	if !errors.Is(err, ErrStepOutputLimit) || calls != 1 {
		t.Fatalf("expected only the execution location and a line limit error, got %d lines, %v", calls, err)
	}
}
