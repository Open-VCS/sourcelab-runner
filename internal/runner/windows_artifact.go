package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Trusted operator actions write a USTAR archive to this pre-existing file.
// Its name is reserved: a repository-provided file is never reused.
const windowsArtifactFile = ".sourcelab-output.tar"

func stageWindowsArtifact(ctx context.Context, original *os.File, privateScratch string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st, err := original.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() < 1024 || st.Size() > managedArtifactLimit {
		return errArtifactExport
	}
	dest, err := os.OpenFile(filepath.Join(privateScratch, artifactCapture), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errArtifactExport
	}
	n, copyErr := io.CopyN(dest, io.NewSectionReader(original, 0, st.Size()), st.Size())
	err = errors.Join(copyErr, dest.Close(), ctx.Err())
	if err != nil || n != st.Size() {
		return errArtifactExport
	}
	return nil
}
