package runner

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func cacheArchiveFixture(t *testing.T, mode int64, name, payload string) []byte {
	t.Helper()
	var encoded bytes.Buffer
	writer := tar.NewWriter(&encoded)
	if err := writer.WriteHeader(&tar.Header{
		Name: name, Size: int64(len(payload)), Typeflag: tar.TypeReg,
		Mode: mode, Uid: 1001, Gid: 1002, Format: tar.FormatUSTAR,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestPipelineCacheArchiveRoundTrip(t *testing.T) {
	ctx := t.Context()
	raw := cacheArchiveFixture(t, 0o777, "compiler/index.bin", "build cache")
	packed, checksum, err := packPipelineCache(ctx, bytes.NewReader(raw))
	if err != nil || len(checksum) != 64 || bytes.Equal(raw, packed) {
		t.Fatalf("noncanonical or invalid packing: %v", err)
	}
	root := t.TempDir()
	stage, err := stagePipelineCache(ctx, root, packed, checksum)
	if err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(stage, "compiler", "index.bin")
	data, err := os.ReadFile(payload)
	if err != nil || string(data) != "build cache" {
		t.Fatalf("round-trip read failed: %v", err)
	}
	info, err := os.Stat(payload)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("cache file does not have the canonical read mode: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "compiler")); !os.IsNotExist(err) {
		t.Fatal("import was not staged separately")
	}
}

func TestPipelineCacheArchiveRejectsCorruptOrNoncanonicalContents(t *testing.T) {
	ctx := t.Context()
	raw := cacheArchiveFixture(t, 0o755, "metadata.json", "{}")
	data, digest, err := packPipelineCache(ctx, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	rawSum := sha256.Sum256(raw)
	tmp := t.TempDir()
	for _, tc := range []struct {
		name    string
		payload []byte
		digest  string
	}{
		{"wrong digest", data, strings.Repeat("a", 64)},
		{"truncated", data[:len(data)-1], digest},
		{"unaccounted bytes", append(bytes.Clone(data), 0), digest},
		{"different formatting", raw, hex.EncodeToString(rawSum[:])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := stagePipelineCache(t.Context(), tmp, tc.payload, tc.digest); err == nil {
				t.Fatal("unverifiable cache staged")
			}
		})
	}
	if _, _, err := packPipelineCache(ctx, strings.NewReader(strings.Repeat("x", maxPipelineCacheArchive+1))); err == nil {
		t.Fatal("oversized cache accepted")
	}
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unsuccessful verification left a staged cache: %v", err)
	}
}
