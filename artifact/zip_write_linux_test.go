package artifact

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
)

func TestExtractZIPPreservesWriteFailure(t *testing.T) {
	// Keep the file size limit and signal handling local to the child process.
	const probe = "DURPDEPLOY_TEST_ZIP_WRITE_FAILURE"
	if os.Getenv(probe) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestExtractZIPPreservesWriteFailure$")
		cmd.Env = append(os.Environ(), probe+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("write failure probe: %v\n%s", err, output)
		}
		return
	}
	filename := artifactPolicyFixture(t, "file")
	var original syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	limit := original
	limit.Cur = 1
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	directory, err := ExtractZIP(t.Context(), filename)
	// The test binary may still need to write coverage data.
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
		t.Fatal(err)
	}
	if directory != "" || !errors.Is(err, syscall.EFBIG) || errors.Is(err, ErrInvalid) {
		t.Fatalf("write failure: directory=%q err=%v", directory, err)
	}
	assertNoPartialExtraction(t, filename)
}
