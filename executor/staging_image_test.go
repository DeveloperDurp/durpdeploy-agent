package executor

import (
	"strings"
	"testing"
)

func TestStagingImageMirror(t *testing.T) {
	for _, prefix := range []string{"", "registry.example.test/hub", "localhost:5000/a/b"} {
		if err := ValidateDockerHubMirror(prefix); err != nil {
			t.Fatal(err)
		}
		r := ContainerExecutor{dockerHubMirror: prefix}
		want := stagingHelperImage
		if prefix != "" {
			want = prefix + "/library/alpine@" + strings.Split(stagingHelperImage, "@")[1]
		}
		if got := r.stagingImage(); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	for _, invalid := range []string{"https://mirror.test", "user:pass@mirror.test", "host", "bad..host", "host:0", "host:65536", "host:", "mirror.test/", "mirror.test/../hub", "mirror.test/hub:tag", "mirror.test/a?b"} {
		if ValidateDockerHubMirror(invalid) == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}
