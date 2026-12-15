package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

const pipelineCacheDigestHeader = "X-SourceLab-Cache-SHA256"

func cacheBuildImageDigest(image string) (string, bool) {
	digest, ok := strings.CutPrefix(image, "sha256:")
	if !ok {
		_, digest, ok = strings.Cut(image, "@sha256:")
	}
	return digest, ok && hexID(digest, 64)
}

var errPipelineCacheUnavailable = errors.New("pipeline cache is unavailable")

// The server derives the repository, trust and cache key from the current
// assignment; the request cannot select a namespace or a different cache key.
func (s *service) pipelineCacheRequest(ctx context.Context, j job, method string, data []byte) (*http.Response, error) {
	if j.PipelineProtocol != pipeline.CacheProtocol || !validPipelineAssignment(s.c, j) || !hexID(j.CacheKeyDigest, 64) ||
		!uuidID(j.ID) || !uuidID(j.Lease) {
		return nil, errPipelineCacheUnavailable
	}
	token, err := s.c.readRunnerToken()
	if err != nil {
		return nil, errWorkerRevoked
	}
	endpoint := strings.TrimRight(s.c.SourceLabURL, "/") + poolWorkerPath + "/" + j.ID + "/cache"
	var body io.Reader
	if method == http.MethodPut {
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, errPipelineCacheUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("X-SourceLab-CI-Lease", j.Lease)
	if method == http.MethodPut {
		digest := sha256.Sum256(data)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(pipelineCacheDigestHeader, hex.EncodeToString(digest[:]))
	}
	return s.client.Do(req)
}

func (s *service) loadPipelineCache(ctx context.Context, j job, scratch string) (string, error) {
	response, err := s.pipelineCacheRequest(ctx, j, http.MethodGet, nil)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		return "", nil
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/octet-stream" ||
		response.Uncompressed || response.Header.Get("Content-Encoding") != "" || response.ContentLength > maxPipelineCacheArchive {
		return "", errPipelineCacheUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxPipelineCacheArchive+1))
	if err != nil || len(data) > maxPipelineCacheArchive {
		return "", errPipelineCacheArchive
	}
	return stagePipelineCache(ctx, scratch, data, response.Header.Get(pipelineCacheDigestHeader))
}

// Prefer a first-writer-wins cache on the wire. Build output is repacked and
// bounded before any bytes leave the runner.
func (s *service) savePipelineCache(ctx context.Context, j job, capture io.Reader) error {
	data, _, err := packPipelineCache(ctx, capture)
	if err != nil {
		return err
	}
	response, err := s.pipelineCacheRequest(ctx, j, http.MethodPut, data)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return errPipelineCacheUnavailable
	}
	return nil
}
