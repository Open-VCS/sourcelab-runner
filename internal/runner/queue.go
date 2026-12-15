package runner

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxPending = 16
	maxRecords = 256
	minHistory = 24 * time.Hour // exceeds SourceLab's automatic retry window
)

type job struct {
	PipelineProtocol string    `json:"pipeline_protocol,omitempty"`
	PipelineJob      string    `json:"pipeline_job,omitempty"`
	CacheKeyDigest   string    `json:"cache_key_digest,omitempty"`
	PipelineDigest   string    `json:"pipeline_digest,omitempty"`
	PipelineApproval string    `json:"pipeline_approval,omitempty"`
	VariablesVersion int       `json:"variables_version,omitempty"`
	RepositoryID     string    `json:"repository_id,omitempty"`
	NativeID         string    `json:"native_repository_id,omitempty"`
	ID               string    `json:"delivery_id"`
	Lease            string    `json:"job_lease,omitempty"`
	OutputCapability string    `json:"output_capability,omitempty"`
	Branch           string    `json:"branch_id"`
	Revision         string    `json:"revision"`
	Created          time.Time `json:"created_at"`
	Updated          time.Time `json:"updated_at"`
	State            string    `json:"state"`
	Result           string    `json:"result,omitempty"`
	Message          string    `json:"message,omitempty"`
	Attempts         int       `json:"status_attempts,omitempty"`
	Next             time.Time `json:"next_status_attempt_at,omitempty"`
	ArtifactBytes    int64     `json:"artifact_bytes,omitempty"`
	ArtifactSHA256   string    `json:"artifact_sha256,omitempty"`
	ArtifactEvicted  bool      `json:"artifact_evicted,omitempty"`
}

func (j job) terminal() bool { return j.State == "reported" || j.State == "report_failed" }
func (j job) key() string {
	key := j.Branch + "-" + j.Revision
	if j.Lease != "" {
		key += "-" + j.Lease
	}
	return key
}

type queue struct {
	mu   sync.Mutex
	dir  string
	lock *os.File
	rows map[string]job
}

func openQueue(c Config) (*queue, error) {
	root := c.StateDirectory
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return nil, errors.New("runner state directory must not use symlinks")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, errors.New("runner state directory must be private (mode 0700)")
	}
	f, err := openQueueLock(filepath.Join(root, "lock"))
	if err != nil {
		return nil, err
	}
	q := &queue{dir: root, lock: f, rows: make(map[string]job)}
	if err := q.load(c); err != nil {
		f.Close()
		return nil, err
	}
	if err := q.reconcileArtifacts(); err != nil {
		f.Close()
		return nil, err
	}
	return q, nil
}

func (q *queue) load(c Config) error {
	// Refuse to reinterpret accepted jobs for different repository identities
	// or hosts after config edits. Branch changes are applied at dispatch.
	want := hex.EncodeToString(stableID(c.SourceLabURL + "\x00" + c.LoreURL + "\x00" + c.authURL() + "\x00" + c.RepositoryID + "\x00" + c.LoreRepositoryID + c.queueScopeSuffix()))
	scope := filepath.Join(q.dir, "scope")
	got, err := os.ReadFile(scope)
	if errors.Is(err, os.ErrNotExist) {
		if err := writeAtomic(q.dir, scope, []byte(want)); err != nil {
			return err
		}
	} else if err != nil || string(got) != want {
		return errors.New("runner state belongs to a different SourceLab or Lore repository")
	}
	dir, err := os.Open(q.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		entries, readErr := dir.ReadDir(32)
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".write-") && e.Type().IsRegular() {
				if err := os.Remove(filepath.Join(q.dir, name)); err != nil {
					return err
				}
				continue
			}
			if !strings.HasSuffix(name, ".json") {
				continue
			}
			if !e.Type().IsRegular() {
				return errors.New("invalid runner job record")
			}
			var j job
			f, err := os.Open(filepath.Join(q.dir, name))
			if err != nil {
				return err
			}
			b, err := io.ReadAll(io.LimitReader(f, 4097))
			f.Close()
			if err != nil || len(b) > 4096 || json.Unmarshal(b, &j) != nil ||
				!uuidID(j.ID) || (c.serverJobs() && !uuidID(j.Lease)) || (!c.serverJobs() && j.Lease != "") || !hexID(j.Branch, 32) || !hexID(j.Revision, 64) || name != j.key()+".json" ||
				!validJobRepository(c, j) || !validPipelineAssignment(c, j) || j.VariablesVersion < 0 || j.VariablesVersion > ciVariablesV1 || (j.VariablesVersion != 0 && (!c.sharedJobs() || c.kubernetesExecutor())) || (c.poolJobs() && j.OutputCapability != "" && !validDAGManagedOutput(c, j)) || !validJobState(j.State) || j.Created.IsZero() || j.Updated.IsZero() || !validArtifactReceipt(j) {
				return errors.New("invalid runner job record")
			}
			if len(q.rows) >= maxRecords {
				return errors.New("runner job history exceeds its configured limit")
			}
			q.rows[j.key()] = j
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func validJobRepository(c Config, j job) bool {
	if c.sharedJobs() {
		return uuidID(j.RepositoryID) && hexID(j.NativeID, 32)
	}
	return j.RepositoryID == "" && j.NativeID == ""
}

func validArtifactReceipt(j job) bool {
	if j.ArtifactBytes == 0 {
		return j.ArtifactSHA256 == "" && (!j.ArtifactEvicted || j.State != "queued" && j.State != "building")
	}
	return !j.ArtifactEvicted && j.State != "queued" && j.State != "building" && j.ArtifactBytes > 0 &&
		j.ArtifactBytes <= int64(maxArtifactMiB+artifactOverheadMiB)<<20 && hexID(j.ArtifactSHA256, 64)
}

func validJobState(state string) bool {
	switch state {
	case "queued", "building", "reporting", "reported", "report_failed":
		return true
	default:
		return false
	}
}

func writeAtomic(dir, dest string, b []byte) error {
	temp, err := os.CreateTemp(dir, ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := io.Copy(temp, bytes.NewReader(b))
	if writeErr != nil {
		temp.Close()
		return writeErr
	}
	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), dest); err != nil {
		return err
	}
	root, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(root.Sync(), root.Close())
}

func (q *queue) store(j job) error {
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(q.dir, filepath.Join(q.dir, j.key()+".json"), append(b, '\n')); err != nil {
		return err
	}
	q.rows[j.key()] = j
	return nil
}

var errQueueFull = errors.New("runner queue full")

func (q *queue) enqueue(e event, now time.Time) error {
	return q.enqueueJob(job{ID: e.ID, Branch: e.Branch.ID, Revision: e.Branch.Revision, Created: now, Updated: now, State: "queued"}, now)
}

func (q *queue) enqueueJob(j job, now time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if saved, exists := q.rows[j.key()]; exists {
		if j.Lease != "" && (saved.ID != j.ID || saved.RepositoryID != j.RepositoryID || saved.NativeID != j.NativeID) {
			return errWebhookShape
		}
		return nil
	}
	var pending int
	var evict []job
	for _, saved := range q.rows {
		if saved.ID == j.ID && saved.Lease == j.Lease {
			if saved.key() != j.key() || saved.RepositoryID != j.RepositoryID || saved.NativeID != j.NativeID {
				return errWebhookShape
			}
			return nil
		}
		if !saved.terminal() {
			pending++
		} else if now.Sub(saved.Updated) >= minHistory {
			evict = append(evict, saved)
		}
	}
	if pending >= maxPending {
		return errQueueFull
	}
	if len(q.rows) >= maxRecords {
		if len(evict) == 0 {
			return errQueueFull
		}
		sort.Slice(evict, func(i, k int) bool { return evict[i].Updated.Before(evict[k].Updated) })
		old := evict[0].key()
		for _, ext := range []string{artifactSuffix, ".log", ".json"} {
			if err := os.Remove(filepath.Join(q.dir, old+ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("prune finished job: %w", err)
			}
		}
		delete(q.rows, old)
	}
	return q.store(j)
}

func (q *queue) next(now time.Time) (job, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var best job
	for _, j := range q.rows {
		if j.terminal() || j.Next.After(now) {
			continue
		}
		if best.ID == "" || j.Created.Before(best.Created) {
			best = j
		}
	}
	return best, best.ID != ""
}

func (q *queue) replace(j job) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.store(j)
}

func (c Config) queueScopeSuffix() string {
	if c.kubernetesExecutor() {
		return "\x00" + c.Trigger + "\x00" + c.CheckoutCredentialDirectory + "\x00kubernetes\x00" + c.Kubernetes.APIOrigin + "\x00" + c.Kubernetes.Namespace
	}
	if c.sharedJobs() {
		return "\x00" + c.Trigger + "\x00" + c.CheckoutCredentialDirectory
	}
	if c.serverJobs() {
		return "\x00" + c.Trigger
	}
	return ""
}
