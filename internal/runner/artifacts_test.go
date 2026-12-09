package runner

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func artifactFixture(t *testing.T, name, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0o4777, Uid: 333}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCollectArtifactNormalizesAndBoundsOutput(t *testing.T) {
	data := artifactFixture(t, "./results/hello.txt", "scope fixture")
	var packed bytes.Buffer
	n, err := canonicalArtifacts(t.Context(), bytes.NewReader(data), &packed, 100)
	if err != nil || n != 1 {
		t.Fatalf("canonical archive: %d %v", n, err)
	}
	in := tar.NewReader(&packed)
	h, err := in.Next()
	if err != nil || h.Name != "results/hello.txt" || h.Mode != 0o644 || h.Uid != 0 || h.Gid != 0 {
		t.Fatalf("metadata not normalized: %+v %v", h, err)
	}
	body, err := io.ReadAll(in)
	if err != nil || string(body) != "scope fixture" {
		t.Fatalf("output changed: %q %v", body, err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		size int64
	}{
		{"over limit", data, 2},
		{"missing end marker", data[:len(data)-1024], 100},
		{"partial end marker", data[:len(data)-512], 100},
		{"non-padding after archive", append(slices.Clone(data), 'x'), 100},
	} {
		if _, err := canonicalArtifacts(t.Context(), bytes.NewReader(tc.data), io.Discard, tc.size); err == nil {
			t.Fatalf("%s accepted", tc.name)
		}
	}
	validPadding := append(slices.Clone(data), make([]byte, 4096)...)
	if _, err := canonicalArtifacts(t.Context(), bytes.NewReader(validPadding), io.Discard, 100); err != nil {
		t.Fatalf("valid block padding: %v", err)
	}
}

func TestArtifactCollectorRefusesUnsafeEntries(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "../escape", Typeflag: tar.TypeReg},
		{Name: "./a/../escape", Typeflag: tar.TypeReg},
		{Name: "/path", Typeflag: tar.TypeReg},
		{Name: "a\\b", Typeflag: tar.TypeReg},
		{Name: "a\n", Typeflag: tar.TypeReg},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "other"},
		{Name: "collision", Typeflag: tar.TypeLink, Linkname: "other"},
		{Name: "fifo", Typeflag: tar.TypeFifo},
		{Name: "special-device", Typeflag: tar.TypeChar},
		{Name: "sparse", Typeflag: tar.TypeGNUSparse},
		{Name: "metadata", Typeflag: tar.TypeReg, PAXRecords: map[string]string{"comment": "ignored"}},
	} {
		paths := artifactPaths{nodes: map[string]byte{}}
		if _, err := paths.add(&h); err == nil {
			t.Fatalf("accepted unsafe artifact entry: %+v", h)
		}
	}
	paths := artifactPaths{nodes: map[string]byte{}}
	if _, err := paths.add(&tar.Header{Name: "directory/file", Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"directory/file", "directory", "directory/file/nested"} {
		if _, err := paths.add(&tar.Header{Name: name, Typeflag: tar.TypeReg}); err == nil {
			t.Fatalf("accepted conflicting path %q", name)
		}
	}
}

func TestArtifactTmpfsAndCaptureKeepWorkAndCredentialsSeparate(t *testing.T) {
	c, _ := fixture(t)
	c.ArtifactMiB, c.MemoryMiB, c.WorkMiB, c.CPUs = 8, 512, 128, 1
	c.Command = []string{"printf", "test"}
	args := dockerBuildArgs(c, "/tmp/job/source", "fixture")
	for _, flag := range []string{"--env=SOURCELAB_ARTIFACT_DIR=/artifacts", "--tmpfs=/artifacts:rw,noexec,nosuid,nodev,size=8m,nr_inodes=2049,mode=1777"} {
		if !slices.Contains(args, flag) {
			t.Errorf("missing output isolation flag %s", flag)
		}
	}
	joined := strings.Join(args, " ")
	if strings.Count(joined, "--mount") != 1 || !strings.Contains(joined, "dst=/source,readonly") ||
		strings.Contains(joined, "/var/run/docker.sock") || strings.Contains(joined, c.StatusToken) {
		t.Fatalf("unexpected writable mounts or host access: %s", joined)
	}
	file, err := os.CreateTemp(t.TempDir(), "capture")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	w := &artifactWriter{file: file, left: 4}
	if n, err := w.Write([]byte("over limit")); err != nil || n != len("over limit") || !w.exceeded {
		t.Fatalf("capture did not drain bounded overflow: %d %v", n, err)
	}
	if st, err := file.Stat(); err != nil || st.Size() != 4 {
		t.Fatalf("capture wrote beyond its limit: %v %v", st, err)
	}
}

func TestKeepArtifactWithReceiptAndEvictOnlyAsRetentionAllows(t *testing.T) {
	c, e := fixture(t)
	c.ArtifactMiB, c.RetainedMiB = 1, 5
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { q.lock.Close() }()
	now := time.Now()
	if err := q.enqueue(e, now); err != nil {
		t.Fatal(err)
	}
	j, _ := q.next(now)
	j.State = "building"
	if err := q.replace(j); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	data := artifactFixture(t, "./output.bin", "scope fixture")
	if err := os.WriteFile(filepath.Join(scratch, artifactCapture), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := q.retainArtifacts(t.Context(), c, &j, scratch, now); err != nil {
		t.Fatal(err)
	}
	j.State = "reported"
	if err := q.replace(j); err != nil {
		t.Fatal(err)
	}
	q.lock.Close()
	q, err = openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(q.dir, j.key()+artifactSuffix)
	stored, err := os.ReadFile(dest)
	digest := sha256.Sum256(stored)
	ok := q.rows[j.key()]
	if err != nil || ok.ArtifactBytes != int64(len(stored)) || ok.ArtifactSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("artifact or durable receipt lost: %+v %v", ok, err)
	}
	if err := q.makeArtifactRoom(ok.ArtifactBytes, 1, now.Add(time.Hour)); err == nil {
		t.Fatal("young receipt lost its artifact")
	}
	if err := q.makeArtifactRoom(ok.ArtifactBytes, 1, now.Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) || !q.rows[j.key()].ArtifactEvicted || q.rows[j.key()].ArtifactSHA256 != "" {
		t.Fatalf("expected cleanup and durable artifact tombstone: %v %+v", err, q.rows[j.key()])
	}
	if err := q.enqueue(e, now.Add(25*time.Hour)); err != nil || len(q.rows) != 1 || !q.rows[j.key()].terminal() {
		t.Fatalf("artifact eviction reopened delivery: %v", err)
	}
	// Simulate an interrupted eviction: file removed, old receipt still on disk.
	if err := q.replace(ok); err != nil {
		t.Fatal(err)
	}
	q.lock.Close()
	q, err = openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	if !q.rows[j.key()].ArtifactEvicted || q.rows[j.key()].ArtifactBytes != 0 {
		t.Fatalf("interrupted cleanup did not reconcile: %+v", q.rows[j.key()])
	}
}

func TestArtifactConfigurationIsOptInAndRejectsIncoherentLimits(t *testing.T) {
	c, _ := fixture(t)
	c.Listen, c.DockerSocket, c.DockerBinary = "127.0.0.1:9088", "/tmp/docker.sock", "/usr/bin/docker"
	c.LoreBinary, c.LoreToken = "/opt/lore/lore", "/private/native"
	c.Image, c.Command = "sha256:"+strings.Repeat("a", 64), []string{"make", "test"}
	c.TimeoutSeconds, c.MemoryMiB, c.WorkMiB, c.CPUs = 900, 256, 64, 1
	if err := c.validate(); err != nil || slices.Contains(dockerBuildArgs(c, "/tmp/job/source", "fixture"), "--env=SOURCELAB_ARTIFACT_DIR=/artifacts") {
		t.Fatalf("artifact default is not a working opt-out: %v", err)
	}
	for _, tc := range []struct{ build, retained int }{{-1, 512}, {257, 512}, {8, 11}, {8, 16385}, {8, 0}} {
		c.ArtifactMiB, c.RetainedMiB = tc.build, tc.retained
		if err := c.validate(); err == nil {
			t.Fatalf("invalid artifact limits accepted: %+v", tc)
		}
	}
	c.ArtifactMiB, c.RetainedMiB = 8, 12
	if err := c.validate(); err != nil {
		t.Fatalf("valid artifact limits rejected: %v", err)
	}
}
