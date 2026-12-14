package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const dagOutputCapability = "dag-attachments-v1"

const managedOutputCapability = "attachments-v1"
const managedLogLimit = 64 << 10
const managedArtifactLimit = 4 << 20

func readManagedOutput(path string, limit int64, tail bool) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, errors.New("managed output must be a private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var prefix []byte
	if info.Size() > limit {
		if !tail {
			return nil, errors.New("managed output exceeds the forge limit")
		}
		prefix = []byte("[Earlier output omitted; the complete retained log is on the runner]\n")
		limit -= int64(len(prefix))
		if _, err = f.Seek(-limit, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errors.New("could not read bounded managed output")
	}
	return append(prefix, b...), nil
}

func (s *service) publishJobOutputs(ctx context.Context, j *job) error {
	if !s.c.PublishLogs && !s.c.PublishArtifacts {
		return nil
	}
	if !uuidID(j.ID) || !uuidID(j.Lease) {
		return errJobLeaseLost
	}
	var issues []error
	if s.c.PublishLogs {
		raw, err := readManagedOutput(filepath.Join(s.q.dir, j.key()+".log"), managedLogLimit, true)
		if err == nil && len(raw) > 0 {
			err = s.uploadJobOutput(ctx, j, "log", raw)
		}
		issues = append(issues, err)
	}
	if s.c.PublishArtifacts && j.ArtifactBytes > 0 {
		raw, err := readManagedOutput(filepath.Join(s.q.dir, j.key()+artifactSuffix), managedArtifactLimit, false)
		if err == nil {
			sum := sha256.Sum256(raw)
			if int64(len(raw)) != j.ArtifactBytes || hex.EncodeToString(sum[:]) != j.ArtifactSHA256 {
				return errors.Join(append(issues, errors.New("managed artifact integrity mismatch"))...)
			}
			err = s.uploadJobOutput(ctx, j, "artifact", raw)
		}
		issues = append(issues, err)
	}
	return errors.Join(issues...)
}

func (s *service) uploadJobOutput(ctx context.Context, j *job, kind string, raw []byte) error {
	path := legacyWorkerPath
	if s.c.poolJobs() {
		if !validDAGManagedOutput(s.c, *j) {
			return errors.New("this pooled job does not support managed output")
		}
		path = poolWorkerPath
	}
	token, err := s.c.readRunnerToken()
	if err != nil {
		return errWorkerRevoked
	}
	url := strings.TrimRight(s.c.SourceLabURL, "/") + path + "/" + j.ID + "/output/" + kind
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-SourceLab-CI-Lease", j.Lease)
	req.Header.Set("Content-Type", "application/octet-stream")
	response, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("job output API HTTP %d", response.StatusCode)
	}
	return nil
}

func validDAGManagedOutput(c Config, j job) bool {
	return c.sharedJobs() && c.RepositoryPipeline && !c.kubernetesExecutor() && (c.PublishLogs || c.PublishArtifacts) &&
		j.PipelineProtocol == pipelineDAGV1 && j.OutputCapability == dagOutputCapability
}
