package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const dagOutputCapability = "dag-attachments-v1"

const managedOutputCapability = "attachments-v1"
const managedLogLimit = 64 << 10
const managedArtifactLimit = 4 << 20

func readManagedOutput(path string, limit int64, tail bool) ([]byte, error) {
	content, _, err := snapshotManagedOutput(path, limit, tail)
	return content, err
}

// snapshotManagedOutput captures the current file length before reading. A
// running build may append while a snapshot is being sent; those bytes belong
// to a later snapshot, not to the previously captured position.
func snapshotManagedOutput(path string, limit int64, tail bool) ([]byte, int64, error) {
	f, err := openPrivateOutputFile(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := current.Size()
	content, err := readManagedOutputWindow(f, size, limit, tail)
	return content, size, err
}

func readManagedOutputWindow(file io.ReaderAt, size, limit int64, tail bool) ([]byte, error) {
	var prefix []byte
	length := size
	if size > limit {
		if !tail {
			return nil, errors.New("managed output exceeds the forge limit")
		}
		prefix = []byte("[Earlier output omitted; the complete retained log is on the runner]\n")
		length = limit - int64(len(prefix))
		if length < 1 {
			return nil, errors.New("managed log limit leaves no room for output")
		}
	}
	content, err := io.ReadAll(io.NewSectionReader(file, size-length, length))
	if err != nil || int64(len(content)) != length {
		return nil, errors.New("could not read bounded managed output")
	}
	return append(prefix, content...), nil
}

func (s *service) publishCompletedJobOutputs(ctx context.Context, j *job, result string) error {
	if !s.c.windowsOutputs() {
		return s.publishJobOutputs(ctx, j)
	}
	if result != "success" && result != "failure" {
		return errors.New("Windows output requires a terminal build result")
	}
	attempt := *j
	if result == "failure" {
		attempt.ArtifactBytes = 0
		attempt.ArtifactSHA256 = ""
	}
	err := s.publishJobOutputs(ctx, &attempt)
	if result == "success" && attempt.ArtifactBytes <= 0 {
		return errors.Join(err, errors.New("required Windows artifact was not retained"))
	}
	return err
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
		if err == nil && len(raw) == 0 && s.c.windowsOutputs() {
			err = errors.New("required Windows log is empty")
		}
		if err == nil && len(raw) > 0 {
			err = s.uploadJobOutput(ctx, j, "log", raw)
		}
		if err != nil && s.c.windowsOutputs() {
			return err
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
	for attempt := 0; ; attempt++ {
		err := s.sendJobOutput(ctx, j, kind, raw, 0)
		if !s.c.windowsOutputs() || err == nil || ctx.Err() != nil || attempt >= 2 || !retryWindowsOutput(err) {
			return err
		}
		wait := time.NewTimer(time.Duration(250*(1<<attempt)) * time.Millisecond)
		select {
		case <-ctx.Done():
			wait.Stop()
			return ctx.Err()
		case <-wait.C:
		}
	}
}

type outputHTTPStatus int

func (e outputHTTPStatus) Error() string { return fmt.Sprintf("job output API HTTP %d", int(e)) }
func retryWindowsOutput(err error) bool {
	var status outputHTTPStatus
	if errors.As(err, &status) {
		return status == http.StatusTooManyRequests || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
	}
	var nerr net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &nerr) && nerr.Timeout()
}

var errLiveOutputUnsupported = errors.New("SourceLab does not support this live job output")

func (s *service) sendJobOutput(ctx context.Context, j *job, kind string, raw []byte, offset int64) error {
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
	if s.c.nativeWindowsExecutor() {
		if !s.c.windowsOutputs() || !dedicatedWindowsJob(s.c, *j) || j.OutputCapability != windowsOutputProtocol || (kind != "log" && kind != "artifact") {
			return errors.New("this Windows job did not negotiate hosted output")
		}
		req.Header.Set(windowsPipelineHeader, "1")
		req.Header.Set(windowsOutputHeader, windowsOutputProtocol)
		req.Header.Set("X-SourceLab-CI-Revision", j.Revision)
		req.Header.Set("X-SourceLab-CI-Pipeline-Digest", j.PipelineDigest)
	}
	if offset > 0 {
		req.Header.Set("X-SourceLab-CI-Log-Offset", strconv.FormatInt(offset, 10))
	}
	response, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if kind == "live-log" && (response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed || response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusConflict) {
		return errLiveOutputUnsupported
	}
	if response.StatusCode != http.StatusNoContent {
		return outputHTTPStatus(response.StatusCode)
	}
	return nil
}

func validDAGManagedOutput(c Config, j job) bool {
	return c.sharedJobs() && c.RepositoryPipeline && !c.kubernetesExecutor() && (c.PublishLogs || c.PublishArtifacts) &&
		j.PipelineProtocol == pipelineDAGV1 && j.OutputCapability == dagOutputCapability
}

func (s *service) publishLiveJobLog(ctx context.Context, j job, interval time.Duration) {
	if !s.c.PublishLiveLogs || !validDAGManagedOutput(s.c, j) {
		return
	}
	path := filepath.Join(s.q.dir, j.key()+".log")
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var last int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			raw, pos, err := snapshotManagedOutput(path, managedLogLimit, true)
			if err != nil || pos <= last || len(raw) == 0 {
				continue
			}
			attempt, cancel := context.WithTimeout(ctx, interval)
			err = s.sendJobOutput(attempt, &j, "live-log", raw, pos)
			cancel()
			if errors.Is(err, errLiveOutputUnsupported) {
				return
			}
			if err == nil {
				last = pos
			}
		}
	}
}
