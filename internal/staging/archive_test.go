package staging

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
)

func TestRoundTripPrivateFilesAndEmptyDirectories(t *testing.T) {
	_, archive, _ := stagingPolicyFixture(t)
	output := t.TempDir()
	if err := Unpack(
		t.Context(),
		bytes.NewReader(archive),
		output,
	); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(output, "nested", "data"))
	if err != nil || string(data) != "contents" {
		t.Fatalf("data=%q err=%v", data, err)
	}
	info, err := os.Stat(filepath.Join(output, "nested", "empty"))
	if err != nil || !info.IsDir() {
		t.Fatalf("empty directory=%v err=%v", info, err)
	}
	info, err = os.Stat(filepath.Join(output, "nested", "data"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private mode=%v err=%v", info, err)
	}
}

func TestArchivesRejectUnsafeEntries(t *testing.T) {
	for _, header := range []tar.Header{
		{Name: "../escape", Typeflag: tar.TypeReg},
		{Name: "/absolute", Typeflag: tar.TypeReg},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/tmp"},
		{Name: "hardlink", Typeflag: tar.TypeLink, Linkname: "data"},
		{Name: "pipe", Typeflag: tar.TypeFifo},
		{Name: "big", Typeflag: tar.TypeReg, Size: MaxBytes + 1},
	} {
		t.Run(header.Name, func(t *testing.T) {
			var archive bytes.Buffer
			writer := tar.NewWriter(&archive)
			if err := writer.WriteHeader(&header); err != nil {
				t.Fatal(err)
			}
			if header.Size == 0 {
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := Unpack(
				t.Context(),
				bytes.NewReader(archive.Bytes()),
				t.TempDir(),
			); !errors.Is(
				err,
				ErrInvalid,
			) {
				t.Fatalf("unsafe entry err=%v", err)
			}
		})
	}
	directory := t.TempDir()
	if err := os.Symlink(
		"/etc/passwd",
		filepath.Join(directory, "link"),
	); err != nil {
		t.Fatal(err)
	}
	if err := Pack(
		t.Context(),
		directory,
		&bytes.Buffer{},
	); !errors.Is(
		err,
		ErrInvalid,
	) {
		t.Fatalf("packing symlink err=%v", err)
	}
}

func TestPackHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Pack(
		ctx,
		t.TempDir(),
		&bytes.Buffer{},
	); !errors.Is(
		err,
		context.Canceled,
	) {
		t.Fatal(err)
	}
}

func TestUnpackAcceptsContainerTarRoot(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	for _, header := range []tar.Header{{Name: "./", Typeflag: tar.TypeDir}, {Name: "./result", Typeflag: tar.TypeReg, Size: 2}} {
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(
		t.Context(),
		bytes.NewReader(archive.Bytes()),
		"",
	); err != nil {
		t.Fatal(err)
	}
}

func singleEntryTAR(t *testing.T, name string, kind byte, data string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: kind, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func TestUnpackAcceptsLegacyRegularFile(t *testing.T) {
	archive := singleEntryTAR(t, "file", tar.TypeReg, "ok")
	// tar.Writer normalizes NUL type flags, so patch the header and its checksum.
	header := archive[:512]
	header[156] = 0
	copy(header[148:156], "        ")
	sum := 0
	for _, b := range header {
		sum += int(b)
	}
	copy(header[148:156], fmt.Sprintf("%06o\x00 ", sum))

	output := t.TempDir()
	if err := Unpack(t.Context(), bytes.NewReader(archive), output); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(output, "file")); err != nil || string(data) != "ok" {
		t.Fatalf("legacy file: %q %v", data, err)
	}
}

func TestUnpackArchiveMinimumAndRootMarkers(t *testing.T) {
	check := func(name string, archive []byte, want error) {
		t.Run(name, func(t *testing.T) {
			for _, output := range []string{"", t.TempDir()} {
				err := Unpack(t.Context(), bytes.NewReader(archive), output)
				if !errors.Is(err, want) {
					t.Errorf("extract=%t: got %v, want %v", output != "", err, want)
				}
			}
		})
	}
	check("empty input", nil, ErrInvalid)
	check("one block", make([]byte, 512), ErrInvalid)
	check("empty archive", make([]byte, 1024), nil)
	// A header and padded body meet the server minimum even without a footer.
	check("no footer", singleEntryTAR(t, "file", tar.TypeReg, "ok")[:1024], nil)
	for _, name := range []string{".", "./."} {
		check("directory "+name, singleEntryTAR(t, name, tar.TypeDir, ""), nil)
		check("regular "+name, singleEntryTAR(t, name, tar.TypeReg, ""), ErrInvalid)
	}
}

func TestUnpackPreservesReadCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Unpack(ctx, bytes.NewReader(make([]byte, 1024)), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context: %v", err)
	}
	for stage, prefix := range map[string]int{"header": 0, "trailer": 1024} {
		t.Run(stage, func(t *testing.T) {
			for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
				reader := io.MultiReader(bytes.NewReader(make([]byte, prefix)), iotest.ErrReader(want))
				err := Unpack(t.Context(), reader, "")
				if !errors.Is(err, want) || errors.Is(err, ErrInvalid) {
					t.Fatalf("got %v, want %v", err, want)
				}
			}
		})
	}
}
