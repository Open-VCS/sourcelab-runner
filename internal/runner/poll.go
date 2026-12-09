package runner

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	pollBaselineFile = "lore-poll-baseline"
	pollWorkspace    = "lore-poll-private"
	pollMaxBaseline  = 4096
	pollScanTimeout  = 45 * time.Second
	pollTipTimeout   = 4 * time.Second
)

func (s *service) servePoll(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	worker, observer := make(chan error, 1), make(chan error, 1)
	go func() { worker <- s.work(ctx) }()
	go func() { observer <- s.observe(ctx) }()
	s.logger.Printf("runner observing %d stock Lore branches locally (no HTTP listener)", len(s.c.Branches))
	select {
	case err := <-worker:
		cancel()
		return errors.Join(err, <-observer)
	case err := <-observer:
		cancel()
		return errors.Join(err, <-worker)
	case <-ctx.Done():
		cancel()
		return errors.Join(<-observer, <-worker)
	}
}

func loadPollBaseline(dir string, enabled []string) (map[string]string, error) {
	out := make(map[string]string)
	file := filepath.Join(dir, pollBaselineFile)
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > pollMaxBaseline {
		return nil, errors.New("invalid private Lore polling baseline")
	}
	raw, err := os.ReadFile(file)
	if err != nil || len(raw) > pollMaxBaseline || json.Unmarshal(raw, &out) != nil || out == nil || len(out) > 32 {
		return nil, errors.New("invalid Lore polling baseline")
	}
	for id, revision := range out {
		if !hexID(id, 32) || !hexID(revision, 64) {
			return nil, errors.New("invalid native branch or revision in polling baseline")
		}
	}
	removed := false
	for id := range out {
		if !slices.Contains(enabled, id) {
			delete(out, id)
			removed = true
		}
	}
	if removed {
		if err := writePollBaseline(dir, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func writePollBaseline(dir string, baseline map[string]string) error {
	raw, err := json.Marshal(baseline)
	if err != nil {
		return err
	}
	return writeAtomic(dir, filepath.Join(dir, pollBaselineFile), append(raw, '\n'))
}

func (s *service) observe(ctx context.Context) error {
	baseline, err := loadPollBaseline(s.q.dir, s.c.Branches)
	if err != nil {
		return err
	}
	private := filepath.Join(s.q.dir, pollWorkspace)
	// Neither stale authentication state nor a half-created clone is
	// reused after restart. Removing this private workspace never touches jobs.
	if err := os.RemoveAll(private); err != nil {
		return err
	}
	if err := os.Mkdir(private, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(private)

	for start := 0; ctx.Err() == nil; start = (start + 1) % len(s.c.Branches) {
		probe, finish := context.WithTimeout(ctx, pollScanTimeout)
		observed, missed := observeLorePins(probe, s.c, private, start)
		finish()
		if ctx.Err() != nil {
			return nil
		}
		if missed > 0 {
			s.logger.Printf("runner could not verify %d configured Lore branch tips; keeping their last observations", missed)
		}
		next, err := s.recordObservations(baseline, observed)
		if err != nil {
			return err
		}
		baseline = next
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(s.c.PollSeconds) * time.Second):
		}
	}
	return nil
}

func (s *service) recordObservations(previous, observed map[string]string) (map[string]string, error) {
	next := maps.Clone(previous)
	now := s.now().UTC()
	for _, id := range s.c.Branches {
		revision, seen := observed[id]
		if !seen {
			continue // A temporary error is never an observed change.
		}
		if revision == "" {
			delete(next, id) // Verified but archived or empty.
			continue
		}
		old, witnessed := previous[id]
		if !witnessed {
			next[id] = revision // A quiet first observation.
			continue
		}
		if revision == old {
			continue
		}
		e := event{
			ID:    uuid.NewSHA1(uuid.NameSpaceOID, []byte("sourcelab-native-poll\x00"+s.c.RepositoryID+"\x00"+s.c.LoreRepositoryID+"\x00"+id+"\x00"+revision)).String(),
			Event: pinEvent, Repository: s.c.RepositoryID, Lore: s.c.LoreRepositoryID,
		}
		e.Branch.ID, e.Branch.Previous, e.Branch.Revision = id, old, revision
		if err := s.q.enqueue(e, now); errors.Is(err, errQueueFull) {
			// Don't record a change as consumed if the durable queue could
			// not admit it. A later sample can retry the then-current tip.
			continue
		} else if err != nil {
			return nil, err
		}
		next[id] = revision
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	if !maps.Equal(previous, next) {
		if err := writePollBaseline(s.q.dir, next); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func observeLorePins(ctx context.Context, c Config, private string, start int) (map[string]string, int) {
	pins := make(map[string]string)
	missed := len(c.Branches)
	token, err := readSecret(c.LoreToken, 4096)
	if err != nil {
		return pins, missed
	}
	home, err := os.MkdirTemp(private, "auth-")
	if err != nil {
		return pins, missed
	}
	defer os.RemoveAll(home)
	env := loreEnvironment(home, c.CAFile)
	login := loreCmd(ctx, c, private, append(env, "LORE_TOKEN="+token),
		"auth", "login", c.LoreURL, "--token-type", "api-key", "--auth-url", c.authURL(), "--no-browser")
	if err := login.Run(); err != nil {
		return pins, missed
	}
	checkout := filepath.Join(private, "metadata")
	if _, err := os.Lstat(checkout); errors.Is(err, os.ErrNotExist) {
		cmd := loreCmd(ctx, c, private, env, "clone", "--bare", "--vfs", "none", c.LoreURL, checkout)
		if err := cmd.Run(); err != nil {
			_ = os.RemoveAll(checkout)
			return pins, missed
		}
	} else if err != nil {
		return pins, missed
	}
	if !stockMetadataIdentity(checkout, c.LoreRepositoryID) {
		_ = os.RemoveAll(checkout)
		return pins, missed
	}
	for offset := range c.Branches {
		if ctx.Err() != nil {
			break
		}
		branch := c.Branches[(start+offset)%len(c.Branches)]
		tip, cancel := context.WithTimeout(ctx, pollTipTimeout)
		cmd := loreCmd(tip, c, checkout, env, "--json", "--remote", "branch", "info", branch)
		out := &cappedBuffer{max: 64 << 10}
		cmd.Stdout = out
		err := cmd.Run()
		cancel()
		if err != nil {
			continue
		}
		revision, ok := verifyPolledTip(out.data.Bytes(), branch)
		if ok {
			pins[branch] = revision
			missed--
		}
	}
	return pins, missed
}

func stockMetadataIdentity(checkout, repository string) bool {
	info, err := os.Lstat(checkout)
	if err != nil || !info.IsDir() {
		return false
	}
	dir, err := os.Open(checkout)
	if err != nil {
		return false
	}
	entries, err := dir.ReadDir(2)
	dir.Close()
	if (err != nil && !errors.Is(err, io.EOF)) || len(entries) != 1 || entries[0].Name() != ".lore" || !entries[0].IsDir() {
		return false // Never accept a workspace containing materialized sources.
	}
	file := filepath.Join(checkout, ".lore", "id")
	info, err = os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 16 {
		return false
	}
	id, err := os.ReadFile(file)
	return err == nil && hex.EncodeToString(id) == repository
}

func verifyPolledTip(out []byte, branch string) (string, bool) {
	var branchInfo struct {
		ID           string
		LatestRemote string
		Archived     bool
	}
	found, complete := false, false
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var record struct {
			Tag  string `json:"tagName"`
			Data json.RawMessage
		}
		switch err := decoder.Decode(&record); {
		case errors.Is(err, io.EOF):
			if !found || !complete {
				return "", false
			}
			if branchInfo.Archived || branchInfo.LatestRemote == strings.Repeat("0", 64) {
				return "", true
			}
			return branchInfo.LatestRemote, true
		case err != nil:
			return "", false
		}
		switch record.Tag {
		case "branchInfo":
			if found || complete || json.Unmarshal(record.Data, &branchInfo) != nil || branchInfo.ID != branch ||
				(!hexID(branchInfo.LatestRemote, 64) && branchInfo.LatestRemote != strings.Repeat("0", 64)) {
				return "", false
			}
			found = true
		case "complete":
			var result struct{ Status *int }
			if complete || !found || json.Unmarshal(record.Data, &result) != nil || result.Status == nil || *result.Status != 0 {
				return "", false
			}
			complete = true
		}
	}
}
