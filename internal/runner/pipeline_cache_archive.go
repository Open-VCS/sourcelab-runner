package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
)

const maxPipelineCacheArchive = 1 << 20

var errPipelineCacheArchive = errors.New("invalid pipeline cache archive")

// packPipelineCache strips container-supplied modes, owner IDs, timestamps and
// other metadata using the existing runner artifact validator. Cache archives
// are not build artifacts: they have a separate and deliberately small limit.
func packPipelineCache(ctx context.Context, input io.Reader) ([]byte, string, error) {
	data, err := io.ReadAll(io.LimitReader(input, maxPipelineCacheArchive+1))
	if err != nil || len(data) > maxPipelineCacheArchive {
		return nil, "", errPipelineCacheArchive
	}
	var output bytes.Buffer
	files, err := canonicalArtifacts(ctx, bytes.NewReader(data), &output, maxPipelineCacheArchive)
	if err != nil || files == 0 || output.Len() > maxPipelineCacheArchive {
		return nil, "", errPipelineCacheArchive
	}
	sealed := output.Bytes()
	digest := sha256.Sum256(sealed)
	return sealed, hex.EncodeToString(digest[:]), nil
}

// stagePipelineCache verifies the digest and complete canonical stream before
// creating a separate import directory. It never mutates the pinned source or
// extracts into a filesystem that a build can write to.
func stagePipelineCache(ctx context.Context, scratch string, data []byte, expected string) (string, error) {
	if len(data) > maxPipelineCacheArchive || !hexID(expected, 64) {
		return "", errPipelineCacheArchive
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != expected {
		return "", errPipelineCacheArchive
	}
	canonical, _, err := packPipelineCache(ctx, bytes.NewReader(data))
	if err != nil || !bytes.Equal(data, canonical) {
		return "", errPipelineCacheArchive
	}
	dir, err := os.MkdirTemp(scratch, ".cache-import-")
	if err != nil {
		return "", err
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(dir)
		}
	}()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := unpackCanonicalCache(ctx, root, bytes.NewReader(data)); err != nil {
		return "", err
	}
	// The job can read a bind-mounted copy of this directory as its
	// unprivileged UID; the enclosing per-attempt host directory is private.
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", err
	}
	complete = true
	return dir, nil
}

// This reader handles only bytes that have already passed canonical validation.
// os.Root also constrains filesystem access independently of tar validation.
func unpackCanonicalCache(ctx context.Context, root *os.Root, input io.Reader) error {
	r := tar.NewReader(input)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeDir {
			if err := cacheImportDirectory(root, h.Name); err != nil {
				return err
			}
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return errPipelineCacheArchive
		}
		if err := cacheImportDirectory(root, path.Dir(h.Name)); err != nil {
			return err
		}
		f, err := root.OpenFile(filepath.FromSlash(h.Name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, r)
		if err := errors.Join(err, f.Chmod(0o644), f.Close()); err != nil {
			return err
		}
	}
}

// The runner service may use a restrictive umask. Only verify/import data
// receives read access; the rest of the per-attempt host tree stays private.
func cacheImportDirectory(root *os.Root, dir string) error {
	if dir == "." {
		return nil
	}
	if err := cacheImportDirectory(root, path.Dir(dir)); err != nil {
		return err
	}
	local := filepath.FromSlash(dir)
	if err := root.Mkdir(local, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return root.Chmod(local, 0o755)
}
