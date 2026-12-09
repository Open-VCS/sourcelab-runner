package kubernetesexecutor

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
)

// SourceLimits constrain both raw tar and expanded file bytes independently.
// They are operator-set, below the granted workspace/storage capacity.
type SourceLimits struct {
	ArchiveBytes int64
	FileBytes    int64
	Entries      int
}

const maxSourceBytes int64 = 64 << 30
const maxSourceEntries = 1_000_000

func (l SourceLimits) valid() bool {
	return l.ArchiveBytes >= 1024 && l.ArchiveBytes <= maxSourceBytes &&
		l.FileBytes >= 0 && l.FileBytes <= l.ArchiveBytes-1024 && l.Entries > 0 && l.Entries <= maxSourceEntries
}

type SourceManifest struct {
	Bytes  int64
	SHA256 string
}

func (m SourceManifest) valid(l SourceLimits) bool {
	if !l.valid() || m.Bytes < 1024 || m.Bytes > l.ArchiveBytes || m.Bytes%512 != 0 || len(m.SHA256) != 64 ||
		strings.ToLower(m.SHA256) != m.SHA256 {
		return false
	}
	_, err := hex.DecodeString(m.SHA256)
	return err == nil
}

// StagedSource owns a private, read-only streaming view of a canonical tar
// created from a completed pinned checkout. Call Close to remove the spool.
type StagedSource struct {
	file     *os.File
	manifest SourceManifest
	claimed  atomic.Bool
}

func (s *StagedSource) Manifest() SourceManifest   { return s.manifest }
func (s *StagedSource) Read(p []byte) (int, error) { return s.file.Read(p) }
func (s *StagedSource) Close() error               { return errors.Join(s.file.Close(), os.Remove(s.file.Name())) }

func validSourcePath(name string) bool {
	if name == "." || len(name) > 1024 || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if len(part) > 255 || strings.EqualFold(part, ".git") || strings.EqualFold(part, ".lore") ||
			strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
	}
	return strings.IndexFunc(name, unicode.IsControl) < 0
}

var errSourceBudget = errors.New("Kubernetes source archive exceeded configured budget")

type sourceWriter struct {
	dest io.Writer
	hash hash.Hash
	left int64
}

func (w *sourceWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		return 0, errSourceBudget
	}
	n, err := w.dest.Write(p)
	_, _ = w.hash.Write(p[:n])
	w.left -= int64(n)
	return n, err
}

type sourceReader struct {
	ctx context.Context
	src io.Reader
}

func (r sourceReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// walkSourceTree bounds enumeration before allocation, then sorts each
// directory for deterministic archive order. Discovered entries (including
// ignored tool metadata roots, but not their children) count against budget.
func walkSourceTree(ctx context.Context, root *os.Root, dir string, left *int, visit func(string, fs.DirEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := root.Open(dir)
	if err != nil {
		return errors.New("cannot open Kubernetes checkout subdirectory")
	}
	entries, err := f.ReadDir(*left + 1)
	closeErr := f.Close()
	if err != nil && err != io.EOF || closeErr != nil {
		return errors.New("cannot walk Kubernetes checkout")
	}
	if len(entries) > *left {
		return errSourceBudget
	}
	*left -= len(entries)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		name := path.Join(dir, entry.Name())
		if err := visit(name, entry); err == fs.SkipDir {
			continue
		} else if err != nil {
			return err
		}
		if entry.IsDir() {
			if err := walkSourceTree(ctx, root, name, left, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

type sourceTrailer struct{ last [1024]byte }

func (t *sourceTrailer) Write(p []byte) (int, error) {
	if len(p) >= len(t.last) {
		copy(t.last[:], p[len(p)-len(t.last):])
	} else {
		copy(t.last[:], t.last[len(p):])
		copy(t.last[len(t.last)-len(p):], p)
	}
	return len(p), nil
}

// StageSource accepts only a completed checkout in an operator-controlled
// directory not mutable by other processes. Never pass credential storage
// or an operator home directory as checkoutRoot. Archive storage must be a
// separate operator-owned directory, outside the checkout.
func StageSource(ctx context.Context, checkoutRoot, archiveDir string, limits SourceLimits) (*StagedSource, error) {
	if !limits.valid() {
		return nil, errors.New("invalid Kubernetes source staging limits")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	checkout, err := filepath.EvalSymlinks(checkoutRoot)
	if err != nil {
		return nil, errors.New("cannot resolve Kubernetes checkout directory")
	}
	checkout, err = filepath.Abs(checkout)
	if err != nil {
		return nil, errors.New("cannot resolve Kubernetes checkout directory")
	}
	spool, err := filepath.EvalSymlinks(archiveDir)
	if err != nil {
		return nil, errors.New("cannot resolve Kubernetes archive directory")
	}
	spool, err = filepath.Abs(spool)
	if err != nil {
		return nil, errors.New("cannot resolve Kubernetes archive directory")
	}
	rel, err := filepath.Rel(checkout, spool)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("Kubernetes archive directory must be outside the checkout")
	}
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return nil, errors.New("cannot open Kubernetes checkout directory")
	}
	defer root.Close()
	f, err := os.CreateTemp(spool, "sourcelab-source-*.tar")
	if err != nil {
		return nil, errors.New("cannot create private Kubernetes source archive")
	}
	defer func() {
		if f != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	sink := &sourceWriter{dest: f, hash: sha256.New(), left: limits.ArchiveBytes}
	tw := tar.NewWriter(sink)
	entries := limits.Entries
	var expanded int64
	err = walkSourceTree(ctx, root, ".", &entries, func(name string, entry fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if strings.EqualFold(entry.Name(), ".git") || strings.EqualFold(entry.Name(), ".lore") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !validSourcePath(name) {
			return errors.New("unsupported Kubernetes checkout path")
		}
		info, err := root.Lstat(name)
		if err != nil {
			return errors.New("cannot inspect Kubernetes checkout entry")
		}
		if info.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0755, Format: tar.FormatPAX})
		}
		if !info.Mode().IsRegular() {
			return errors.New("Kubernetes checkout contains unsupported file type")
		}
		size := info.Size()
		if size < 0 || size > limits.FileBytes-expanded {
			return errSourceBudget
		}
		expanded += size
		file, err := root.Open(name)
		if err != nil {
			return errors.New("cannot open Kubernetes checkout entry")
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Size() != size {
			return errors.New("Kubernetes checkout changed after pinning")
		}
		mode := int64(0644)
		if opened.Mode().Perm()&0111 != 0 {
			mode = 0755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: size, Typeflag: tar.TypeReg, Mode: mode, Format: tar.FormatPAX}); err != nil {
			return err
		}
		if _, err := io.CopyN(tw, sourceReader{ctx, file}, size); err != nil {
			return err
		}
		after, err := file.Stat()
		if err != nil || after.Size() != size || !after.ModTime().Equal(opened.ModTime()) {
			return errors.New("Kubernetes checkout changed while staging")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err = tw.Close(); err != nil {
		return nil, err
	}
	// Close the writable descriptor and reopen only for reading. The spool
	// directory is operator-owned and must not be writable by job workloads.
	archiveName := f.Name()
	if err = f.Close(); err != nil {
		return nil, err
	}
	readFile, err := os.Open(archiveName)
	if err != nil {
		return nil, err
	}
	f = nil
	return &StagedSource{file: readFile, manifest: SourceManifest{Bytes: limits.ArchiveBytes - sink.left, SHA256: hex.EncodeToString(sink.hash.Sum(nil))}}, nil
}

// ReceiveSource populates a quarantine in an operator-initialized private,
// empty workspace while its pipeline is still gated. The caller must not
// release the gate until its authenticated transport confirms this helper's
// success and revalidates the exact Pod/lease.
func ReceiveSource(ctx context.Context, workspace string, input io.Reader, manifest SourceManifest, limits SourceLimits) error {
	if !manifest.valid(limits) {
		return errors.New("invalid Kubernetes source manifest")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return errors.New("cannot open Kubernetes workload workspace")
	}
	defer root.Close()
	if err = root.Mkdir(".incoming", 0700); err != nil {
		return errors.New("Kubernetes source staging already in progress or workspace inaccessible")
	}
	defer root.RemoveAll(".incoming")
	if _, err = root.Lstat("source"); !errors.Is(err, os.ErrNotExist) {
		return errors.New("Kubernetes source already published or workspace inaccessible")
	}
	bounded := &io.LimitedReader{R: sourceReader{ctx, input}, N: manifest.Bytes}
	sum := sha256.New()
	trailer := new(sourceTrailer)
	reader := tar.NewReader(io.TeeReader(bounded, io.MultiWriter(sum, trailer)))
	entries := 0
	var expanded int64
	for {
		h, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("invalid Kubernetes source archive")
		}
		entries++
		if entries > limits.Entries {
			return errSourceBudget
		}
		if !validSourcePath(h.Name) || h.Linkname != "" || h.Uid != 0 || h.Gid != 0 ||
			(h.Mode != 0644 && h.Mode != 0755) {
			return errors.New("invalid Kubernetes source archive entry")
		}
		// Only long paths and file sizes written canonically by Go's tar writer
		// may use PAX. Sparse, xattr and vendor-specific metadata are unsupported.
		for key := range h.PAXRecords {
			if key != "path" && key != "size" {
				return errors.New("unsupported Kubernetes source archive metadata")
			}
		}
		name := path.Join(".incoming", h.Name)
		switch h.Typeflag {
		case tar.TypeDir:
			if h.Size != 0 || h.Mode != 0755 {
				return errors.New("invalid Kubernetes source directory")
			}
			if err = root.Mkdir(name, 0755); err != nil {
				return errors.New("cannot create Kubernetes source directory")
			}
		case tar.TypeReg:
			if h.Size < 0 || h.Size > limits.FileBytes-expanded {
				return errSourceBudget
			}
			expanded += h.Size
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fs.FileMode(h.Mode))
			if err != nil {
				return errors.New("cannot create Kubernetes source file")
			}
			_, copyErr := io.CopyN(f, sourceReader{ctx, reader}, h.Size)
			closeErr := f.Close()
			if copyErr != nil || closeErr != nil {
				return errors.New("cannot write Kubernetes source file")
			}
		default:
			return errors.New("unsupported Kubernetes source archive type")
		}
	}
	if bounded.N != 0 || *trailer != (sourceTrailer{}) || hex.EncodeToString(sum.Sum(nil)) != manifest.SHA256 {
		return errors.New("Kubernetes source archive length or digest mismatch")
	}
	// Buffer nothing past the limit. The sender must close its stdin stream.
	var extra [1]byte
	n, err := io.ReadFull(sourceReader{ctx, input}, extra[:])
	if n != 0 || err != io.EOF {
		return errors.New("Kubernetes source archive did not end at declared size")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err = root.Rename(".incoming", "source"); err != nil {
		return errors.New("cannot publish Kubernetes source")
	}
	return nil
}
