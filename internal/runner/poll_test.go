package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLorePollingUsesOnlyVerifiedAuthoritativeTips(t *testing.T) {
	branch := strings.Repeat("a", 32)
	next := strings.Repeat("b", 64)
	event := fmt.Sprintf(`{"tagName":"branchInfo","data":{"id":%q,"latestRemote":%q,"archived":false}}`, branch, next)
	finish := `{"tagName":"complete","data":{"status":0}}`
	for _, tc := range []struct {
		raw  string
		want string
		ok   bool
	}{
		{event + "\n" + finish, next, true},
		{strings.Replace(event, next, strings.Repeat("0", 64), 1) + "\n" + finish, "", true},
		{strings.Replace(event, "false", "true", 1) + "\n" + finish, "", true},
		{event, "", false},
		{finish + "\n" + event, "", false},
		{event + "\n" + event + "\n" + finish, "", false},
		{strings.Replace(event, branch, strings.Repeat("c", 32), 1) + "\n" + finish, "", false},
		{strings.Replace(event, "latestRemote", "latest", 1) + "\n" + finish, "", false},
		{event + "\n" + strings.Replace(finish, ":0", ":1", 1), "", false},
	} {
		if got, ok := verifyPolledTip([]byte(tc.raw), branch); got != tc.want || ok != tc.ok {
			t.Fatalf("verify %q = %q/%v, want %q/%v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestLorePollingPersistsQuietBaselineAndDoesNotConsumeFullQueue(t *testing.T) {
	c, e := fixture(t)
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { q.lock.Close() }()
	old, tip, later := strings.Repeat("d", 64), strings.Repeat("e", 64), strings.Repeat("f", 64)
	now := time.Now()
	branch := c.Branches[0]
	s := service{q: q, c: c, now: func() time.Time { return now }, wake: make(chan struct{}, 1)}
	apply := func(from map[string]string, seen map[string]string) map[string]string {
		t.Helper()
		result, err := s.recordObservations(from, seen)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	base := apply(map[string]string{}, map[string]string{branch: old})
	if len(q.rows) != 0 || base[branch] != old {
		t.Fatalf("first observation was not quiet and durable: %+v", base)
	}
	q.lock.Close()
	q, err = openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	s.q = q
	base, err = loadPollBaseline(q.dir, c.Branches)
	if err != nil || base[branch] != old {
		t.Fatalf("baseline not recovered: %+v %v", base, err)
	}
	if got := apply(base, nil); got[branch] != old || len(q.rows) != 0 {
		t.Fatal("temporary read error consumed the baseline")
	}
	next := apply(base, map[string]string{branch: tip})
	if next[branch] != tip || len(q.rows) != 1 {
		t.Fatalf("verified change not queued: %+v", next)
	}
	saved := q.rows[branch+"-"+tip]
	if !uuidID(saved.ID) || saved.Revision != tip || saved.Branch != branch || saved.State != "queued" {
		t.Fatalf("wrong job identity: %+v", saved)
	}
	now = now.Add(time.Minute)
	_ = apply(base, map[string]string{branch: tip}) // crash before baseline write
	if len(q.rows) != 1 || !q.rows[branch+"-"+tip].Created.Equal(saved.Created) {
		t.Fatal("recovered observation requeued existing work")
	}
	for i := range maxPending - 1 {
		e.ID = "c283c5e6-ffff-41f8-a421-18765101a9" + strconv.FormatUint(uint64(16+i), 16)
		e.Branch.Revision = strings.Repeat("b", 62) + strconv.FormatUint(uint64(16+i), 16)
		if err := q.enqueue(e, now); err != nil {
			t.Fatal(err)
		}
	}
	full := apply(next, map[string]string{branch: later})
	if full[branch] != tip || len(q.rows) != maxPending {
		t.Fatal("full queue consumed a branch change")
	}
	if paused := apply(full, map[string]string{branch: ""}); len(paused) != 0 {
		t.Fatal("verified inactive branch kept a stale baseline")
	}
	f, err := os.Stat(filepath.Join(q.dir, pollBaselineFile))
	if err != nil || f.Mode().Perm() != 0o600 {
		t.Fatalf("baseline not stored privately: %v %v", f, err)
	}
}
