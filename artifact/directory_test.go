package artifact

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExtractZIPAcceptsSharedParentsAndExplicitDirectory(t *testing.T) {
	// An implicit parent may later be declared once without losing its files.
	filename := artifactPolicyFixture(t, "app/file.txt", "app/", "app/other.txt")
	// When
	directory, err := ExtractZIP(t.Context(), filename)
	// Then
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	contents, err := os.ReadFile(filepath.Join(directory, "app/file.txt"))
	if err != nil || string(contents) != "data" {
		t.Fatalf("contents=%q error=%v", contents, err)
	}
}
