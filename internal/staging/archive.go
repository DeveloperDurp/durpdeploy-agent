// Package staging transports regular files in a deployment's private workspace.
package staging

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/DeveloperDurp/durpdeploy-agent/resourcepolicy"
)

const MaxBytes int64 = 512 << 20
const MaxArchive int64 = MaxBytes + (32 << 20)
const MaxFiles = 20000

var ErrInvalid = errors.New("invalid staging archive")

func Pack(
	ctx context.Context,
	directory string,
	target io.Writer,
) error {
	return PackWithPolicy(ctx, directory, target, resourcepolicy.Defaults().Staging)
}

// PackWithPolicy applies a copied, validated policy to the complete TAR output.
// The caller must discard partial output when packing fails.
func PackWithPolicy(
	ctx context.Context,
	directory string,
	target io.Writer,
	policy resourcepolicy.Staging,
) (result error) {
	if err := policy.Validate(); err != nil {
		return err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, root.Close()) }()
	writer := tar.NewWriter(&boundedWriter{target: target, remaining: policy.ArchiveBytes})
	defer func() { result = errors.Join(result, writer.Close()) }()
	var total int64
	var count int64
	return fs.WalkDir(
		root.FS(),
		".",
		func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if name == "." {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() && !info.IsDir() || !validName(name) {
				return ErrInvalid
			}
			count++
			if count > policy.Entries {
				return ErrInvalid
			}
			header := PackHeader(name, info)
			if header.Size > policy.PayloadBytes-total {
				return ErrInvalid
			}
			total += header.Size
			if err := writer.WriteHeader(header); err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			file, err := root.Open(name)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(
				writer,
				&boundedReader{cancelled: ctx.Err, source: file, remaining: -1},
				header.Size,
			)
			return errors.Join(copyErr, file.Close())
		},
	)
}

// PackHeader sets fixed TAR metadata for a regular file or directory.
func PackHeader(name string, info fs.FileInfo) *tar.Header {
	header := &tar.Header{
		Name:     name,
		Mode:     0644,
		Size:     info.Size(),
		Typeflag: tar.TypeReg,
		Uid:      65534,
		Gid:      65534,
	}
	if info.IsDir() {
		header.Mode = 0755
		header.Size = 0
		header.Typeflag = tar.TypeDir
	}
	return header
}

// Unpack validates even when directory is empty, before importing into a volume.
func Unpack(
	ctx context.Context,
	source io.Reader,
	directory string,
) error {
	return UnpackWithPolicy(ctx, source, directory, resourcepolicy.Defaults().Staging)
}

// UnpackWithPolicy validates the full TAR and applies the captured staging limits.
// The caller owns cleanup of the destination after any failure.
func UnpackWithPolicy(
	ctx context.Context,
	source io.Reader,
	directory string,
	policy resourcepolicy.Staging,
) (result error) {
	if err := policy.Validate(); err != nil {
		return err
	}
	var root *os.Root
	if directory != "" {
		var err error
		root, err = os.OpenRoot(directory)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, root.Close()) }()
	}
	limit := policy.ArchiveBytes + 1
	archive := &io.LimitedReader{R: source, N: limit}
	bounded := &boundedReader{
		cancelled: ctx.Err,
		source:    archive,
	}
	reader := tar.NewReader(bounded)
	seen := make(map[string]bool)
	declared := make(map[string]bool)
	var total int64
	for {
		bounded.remaining = 16 << 20
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return tarReadError(err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(header.Name, "./"), "/")
		if (name == "." || name == "") && header.Typeflag == tar.TypeDir &&
			header.Size == 0 {
			continue
		}
		header.Name = name
		if declared[name] {
			return ErrInvalid
		}
		if err := validateEntry(header, seen, total, policy); err != nil {
			return err
		}
		declared[name] = true
		total += header.Size
		bounded.remaining = header.Size
		if err := restoreEntry(root, header, reader); err != nil {
			return err
		}
	}
	bounded.remaining = 16 << 20
	if err := validateTrailer(bounded); err != nil {
		return err
	}
	// Match the server's minimum archive size without requiring a specific footer.
	if limit-archive.N < 1024 || archive.N == 0 {
		return ErrInvalid
	}
	return ctx.Err()
}

func validName(name string) bool {
	return name != "." && fs.ValidPath(name) && len(name) <= 4096 &&
		!strings.ContainsAny(name, "\\\x00")
}

func validateEntry(
	header *tar.Header,
	seen map[string]bool,
	total int64,
	policy resourcepolicy.Staging,
) error {
	name := header.Name
	if !validName(name) {
		return ErrInvalid
	}
	isDir := header.Typeflag == tar.TypeDir
	if priorDirectory, exists := seen[name]; exists &&
		(!priorDirectory || !isDir) {
		return ErrInvalid
	}
	if header.Size < 0 ||
		header.Size > policy.PayloadBytes-total {
		return ErrInvalid
	}
	if !isDir && header.Typeflag != tar.TypeReg || isDir && header.Size != 0 {
		return ErrInvalid
	}
	seen[name] = isDir
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		if int64(len(seen)) > policy.Entries {
			return ErrInvalid
		}
		if dir, exists := seen[parent]; exists && !dir {
			return ErrInvalid
		}
		seen[parent] = true
	}
	if int64(len(seen)) > policy.Entries {
		return ErrInvalid
	}
	return nil
}

func restoreEntry(root *os.Root, header *tar.Header, reader *tar.Reader) error {
	if header.Typeflag == tar.TypeDir {
		if root != nil {
			return root.MkdirAll(header.Name, 0700)
		}
		return nil
	}
	if root == nil {
		_, err := io.Copy(io.Discard, reader)
		return err
	}
	if err := root.MkdirAll(path.Dir(header.Name), 0700); err != nil {
		return err
	}
	file, err := root.OpenFile(
		header.Name,
		os.O_CREATE|os.O_EXCL|os.O_WRONLY,
		0600,
	)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, reader)
	return errors.Join(copyErr, file.Close())
}

func tarReadError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return ErrInvalid
}

func validateTrailer(bounded io.Reader) error {
	trailer, err := io.ReadAll(io.LimitReader(bounded, (16<<20)+1))
	if err != nil {
		return tarReadError(err)
	}
	if len(trailer) > 16<<20 {
		return ErrInvalid
	}
	for _, value := range trailer {
		if value != 0 {
			return ErrInvalid
		}
	}
	return nil
}

type boundedWriter struct {
	target    io.Writer
	remaining int64
}

func (w *boundedWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.remaining {
		return 0, ErrInvalid
	}
	n, err := w.target.Write(data)
	w.remaining -= int64(n)
	return n, err
}

type boundedReader struct {
	cancelled func() error
	source    io.Reader
	remaining int64
}

func (r *boundedReader) Read(data []byte) (int, error) {
	if err := r.cancelled(); err != nil {
		return 0, err
	}
	if r.remaining == 0 {
		return 0, ErrInvalid
	}
	if r.remaining > 0 && int64(len(data)) > r.remaining {
		data = data[:r.remaining]
	}
	n, err := r.source.Read(data)
	if r.remaining > 0 {
		r.remaining -= int64(n)
	}
	return n, err
}
