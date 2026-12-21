package runner

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxArtifactMiB       = 256
	maxArtifactEntries   = 2048
	artifactOverheadMiB  = 4
	artifactCapture      = "artifact-output.capture"
	artifactSuffix       = ".artifacts.tar"
	maxArtifactPath      = 240
	maxArtifactPathDepth = 16
)

var errArtifactExport = errors.New("runner could not capture a bounded artifact stream")

// Keep draining once the cap is reached so timeout and container cleanup
// remain controlled by Docker even if a build produces an invalid stream.
type artifactWriter struct {
	file     *os.File
	left     int64
	exceeded bool
	failed   bool
}

func (w *artifactWriter) Write(p []byte) (int, error) {
	n := len(p)
	if int64(n) > w.left {
		w.exceeded = true
		p = p[:w.left]
	}
	if len(p) == 0 {
		return n, nil
	}
	written, err := w.file.Write(p)
	w.left -= int64(written)
	if err != nil || written != len(p) {
		w.failed = true
		return written, errors.Join(err, io.ErrShortWrite)
	}
	return n, nil
}

func artifactLimit(c Config) int64 { return int64(c.ArtifactMiB+artifactOverheadMiB) << 20 }

type artifactReader struct {
	ctx context.Context
	r   io.Reader
	n   int64
}

func (r *artifactReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(b)
	r.n += int64(n)
	return n, err
}

type artifactPaths struct {
	nodes map[string]byte
	root  bool
}

func (s *artifactPaths) add(h *tar.Header) (string, error) {
	if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
		return "", errors.New("artifact paths must be regular files or directories")
	}
	if h.Linkname != "" || len(h.PAXRecords) != 0 || len(h.Xattrs) != 0 {
		return "", errors.New("artifact uses unsupported link or extended tar metadata")
	}
	name := strings.TrimPrefix(h.Name, "./")
	if h.Typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
		if name == "." || h.Name == "./" {
			if s.root || h.Size != 0 {
				return "", errors.New("artifact contains invalid root metadata")
			}
			s.root = true
			return "", nil
		}
	}
	if name == "" || len(name) > maxArtifactPath || !utf8.ValidString(name) ||
		strings.ContainsAny(name, "\\:") || strings.ContainsFunc(name, unicode.IsControl) ||
		strings.HasPrefix(name, "/") || name != path.Clean(name) || name == "." || name == ".." || strings.HasPrefix(name, "../") ||
		strings.Count(name, "/") >= maxArtifactPathDepth {
		return "", errors.New("artifact contains an invalid relative path")
	}
	const implicitDir = 1
	if prior, exists := s.nodes[name]; exists && (prior != implicitDir || h.Typeflag != tar.TypeDir) {
		return "", errors.New("artifact contains duplicate paths or a file used as a directory")
	}
	for base := path.Dir(name); base != "."; base = path.Dir(base) {
		if kind, known := s.nodes[base]; known {
			if kind == tar.TypeReg {
				return "", errors.New("artifact contains a file used as a directory")
			}
		} else {
			s.nodes[base] = implicitDir
		}
	}
	s.nodes[name] = h.Typeflag
	return name, nil
}

// Repack, rather than retaining the incoming tar. No untrusted permissions,
// timestamps, ids, links, special files or metadata are copied to disk.
func canonicalArtifacts(ctx context.Context, r io.Reader, w io.Writer, payloadLimit int64) (int, error) {
	source := &artifactReader{ctx: ctx, r: r}
	in := tar.NewReader(source)
	out := tar.NewWriter(w)
	paths := artifactPaths{nodes: make(map[string]byte)}
	files, entries := 0, 0
	var lastSize int64
	for {
		before := source.n
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			// archive/tar also accepts a bare EOF or a partial terminator.
			// Require the full two-block end marker after the last entry's padding.
			expected := (512-lastSize%512)%512 + 1024
			if source.n-before != expected {
				return 0, errors.New("artifact stream is missing its complete end marker")
			}
			break
		}
		if err != nil {
			return 0, err
		}
		if h.Size < 0 || h.Size > payloadLimit || h.Typeflag == tar.TypeDir && h.Size != 0 {
			return 0, errors.New("artifact entry count or expanded size exceeds its limit")
		}
		lastSize = h.Size
		name, err := paths.add(h)
		if err != nil {
			return 0, err
		}
		if name == "" {
			continue
		}
		entries++
		if entries > maxArtifactEntries {
			return 0, errors.New("artifact contains too many entries")
		}
		payloadLimit -= h.Size
		mode := int64(0o644)
		if h.Typeflag == tar.TypeDir {
			mode = 0o755
		} else {
			files++
		}
		if err := out.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: h.Size, Typeflag: h.Typeflag, Format: tar.FormatUSTAR}); err != nil {
			return 0, err
		}
		if _, err := io.Copy(out, in); err != nil {
			return 0, err
		}
	}
	// A normal tar may add zero padding after its end-of-archive blocks.
	// Don't accept an appended alternate archive or other unaccounted data.
	var padding [8192]byte
	for {
		n, err := source.Read(padding[:])
		for _, b := range padding[:n] {
			if b != 0 {
				return 0, errors.New("artifact contains data after its first archive")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	return files, out.Close()
}

func (q *queue) retainArtifacts(ctx context.Context, c Config, j *job, scratch string, now time.Time) error {
	capture, err := os.Open(filepath.Join(scratch, artifactCapture))
	if err != nil {
		return errArtifactExport
	}
	defer capture.Close()
	input, err := capture.Stat()
	if err != nil || !input.Mode().IsRegular() || input.Size() < 1024 || input.Size() > artifactLimit(c) {
		return errArtifactExport
	}
	// Both temporary and final archive paths are private runner-owned state,
	// inaccessible within the job's read-only source mount and tmpfses.
	out, err := os.CreateTemp(scratch, ".archive-")
	if err != nil {
		return err
	}
	defer out.Close()
	digest := sha256.New()
	files, err := canonicalArtifacts(ctx, io.LimitReader(capture, artifactLimit(c)), io.MultiWriter(out, digest), int64(c.ArtifactMiB)<<20)
	if err != nil {
		return err
	}
	if files == 0 {
		if c.windowsOutputs() {
			return errArtifactExport
		}
		return nil
	}
	info, err := out.Stat()
	if err != nil || info.Size() > artifactLimit(c) || info.Size() <= 0 || (c.windowsOutputs() && info.Size() > managedArtifactLimit) {
		return errArtifactExport
	}
	if err := errors.Join(out.Sync(), out.Close()); err != nil {
		return err
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.makeArtifactRoom(int64(c.RetainedMiB)<<20, info.Size(), now); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dest := filepath.Join(q.dir, j.key()+artifactSuffix)
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return errors.New("runner refused to replace an existing artifact")
	}
	if err = publishQueueFile(q.dir, out.Name(), dest); err != nil {
		_ = os.Remove(dest)
		return err
	}
	j.ArtifactBytes, j.ArtifactSHA256 = info.Size(), hex.EncodeToString(digest.Sum(nil))
	return nil
}

// Callers hold the queue lock. Drop artifact files, not their deduplication
// receipts, and only after the existing minimum receipt history window.
func (q *queue) makeArtifactRoom(limit, need int64, now time.Time) error {
	remaining := limit - need
	var eligible []job
	for _, row := range q.rows {
		remaining -= row.ArtifactBytes
		if row.ArtifactBytes > 0 && row.terminal() && now.Sub(row.Updated) >= minHistory {
			eligible = append(eligible, row)
		}
	}
	if remaining >= 0 {
		return nil
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].Updated.Equal(eligible[j].Updated) {
			return eligible[i].key() < eligible[j].key()
		}
		return eligible[i].Updated.Before(eligible[j].Updated)
	})
	needed := 0
	for _, row := range eligible {
		remaining += row.ArtifactBytes
		needed++
		if remaining >= 0 {
			break
		}
	}
	if remaining < 0 {
		return errors.New("retained artifacts are at their configured limit")
	}
	for _, row := range eligible[:needed] {
		if err := os.Remove(filepath.Join(q.dir, row.key()+artifactSuffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		row.ArtifactBytes, row.ArtifactSHA256, row.ArtifactEvicted = 0, "", true
		if err := q.store(row); err != nil {
			return err
		}
	}
	return nil
}

// A crash may interrupt eviction between removing the archive and updating
// its receipt. Reconcile after reading the directory, retaining history.
func (q *queue) reconcileArtifacts() error {
	for _, row := range q.rows {
		if row.ArtifactBytes == 0 {
			continue
		}
		info, err := os.Lstat(filepath.Join(q.dir, row.key()+artifactSuffix))
		if errors.Is(err, os.ErrNotExist) {
			row.ArtifactBytes, row.ArtifactSHA256, row.ArtifactEvicted = 0, "", true
			if err := q.store(row); err != nil {
				return err
			}
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != row.ArtifactBytes {
			return errors.New("invalid private runner artifact archive")
		}
		f, err := openPrivateOutputFile(filepath.Join(q.dir, row.key()+artifactSuffix))
		if err != nil {
			return errors.New("invalid private runner artifact archive")
		}
		f.Close()
	}
	return nil
}
