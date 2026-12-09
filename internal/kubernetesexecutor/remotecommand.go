package kubernetesexecutor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

const gatePath = "/usr/local/bin/sourcelab-job-gate"
const releaseInput = "SOURCE-LAB-RELEASE-V1\n"

// Kubernetes' Downward API exposes the canonical UUID. Reject text that
// cannot have come from a real Pod UID, independently of URL path checks.
var kubePodUID = regexp.MustCompile("^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$")

// LeaseCheck must confirm the caller still owns the exact live attempt. It
// must honour context cancellation and may be invoked from a stream goroutine.
type LeaseCheck func(context.Context) error

// ValidPodUID validates the Downward API identity used by the fixed gate.
func ValidPodUID(uid string) bool { return kubePodUID.MatchString(uid) }

// RunStaged is an internal execution primitive, not a runner capability.
// It requires an operator-admitted, isolated namespace and the trusted image
// with UID-bound receive/release helpers. Source is consumed only once and
// is still owned by the caller. Cancel ctx immediately when the lease is lost.
func (c *Controller) RunStaged(ctx context.Context, source *StagedSource, lease LeaseCheck) (JobResult, error) {
	if source == nil || source.file == nil || lease == nil {
		return JobResult{}, errors.New("verified Kubernetes source and live lease required")
	}
	if !source.claimed.CompareAndSwap(false, true) {
		return JobResult{}, errors.New("Kubernetes staged source already consumed")
	}
	if _, err := source.file.Seek(0, io.SeekStart); err != nil {
		return JobResult{}, errors.New("Kubernetes staged source unavailable")
	}
	if err := lease(ctx); err != nil {
		return JobResult{}, errors.New("Kubernetes job lease unavailable")
	}
	return c.run(ctx, func(ctx context.Context, job kubeMetadata, pod kubePod, attempt string) error {
		m := source.Manifest()
		verify := func(ctx context.Context) error {
			current, err := apiDecode[kubeJob](c, ctx, http.MethodGet, c.jobs()+"/"+job.Name, nil)
			if err != nil {
				return err
			}
			if !c.verifiesJob(current, job.Name, attempt, job.UID) || current.Metadata.DeletionTimestamp != nil {
				return errors.New("Kubernetes Job changed before workload input")
			}
			now, err := apiDecode[kubePod](c, ctx, http.MethodGet, c.pods()+"/"+pod.Metadata.Name, nil)
			if err != nil {
				return err
			}
			if !c.verifyPod(now, job, attempt) || now.Metadata.UID != pod.Metadata.UID || now.Metadata.Name != pod.Metadata.Name || !podRunning(now) {
				return errors.New("Kubernetes Pod changed before workload input")
			}
			if err := lease(ctx); err != nil {
				return errors.New("Kubernetes job lease unavailable")
			}
			return ctx.Err()
		}
		if err := c.gateExec(ctx, pod.Metadata, verify, source, m.Bytes, "SOURCELAB-STAGED "+m.SHA256+"\n",
			"receive-v1", strconv.FormatInt(m.Bytes, 10), m.SHA256); err != nil {
			return err
		}
		return c.gateExec(ctx, pod.Metadata, verify, strings.NewReader(releaseInput), int64(len(releaseInput)),
			"SOURCELAB-RELEASED\n", "release-v1")
	})
}

func podRunning(p kubePod) bool {
	statuses := p.Status.ContainerStatuses
	return p.Status.Phase == "Running" && len(statuses) == 1 && statuses[0].Name == "workload" &&
		statuses[0].State.Running != nil && statuses[0].State.Terminated == nil
}

type gateTranscript struct {
	mu        sync.Mutex
	expected  string
	uidLength int
	position  int
	ready     chan struct{}
	cancel    context.CancelFunc
	invalid   bool
	inputEOF  *atomic.Bool
}

func (t *gateTranscript) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.invalid || (t.position+len(p) > t.uidLength && !t.inputEOF.Load()) || len(p) > len(t.expected)-t.position ||
		!bytes.Equal(p, []byte(t.expected[t.position:t.position+len(p)])) {
		t.invalid = true
		t.cancel()
		return 0, errors.New("Kubernetes helper response did not match")
	}
	before := t.position
	t.position += len(p)
	if before < t.uidLength && t.position >= t.uidLength {
		close(t.ready)
	}
	return len(p), nil
}
func (t *gateTranscript) complete() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.invalid && t.position == len(t.expected)
}

type quietGate struct{ cancel context.CancelFunc }

func (q quietGate) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	q.cancel()
	return 0, errors.New("unexpected Kubernetes helper stderr")
}

type boundGateInput struct {
	ctx         context.Context
	cancel      context.CancelFunc
	ready       <-chan struct{}
	verify      func(context.Context) error
	source      io.Reader
	remaining   int64
	admitted    bool
	beforeInput func()
	eof         atomic.Bool
}

func (r *boundGateInput) Read(p []byte) (int, error) {
	if !r.admitted {
		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-r.ready:
		}
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		if err := r.verify(r.ctx); err != nil {
			r.cancel()
			return 0, errors.New("Kubernetes workload or lease changed before input")
		}
		r.beforeInput()
		r.admitted = true
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.remaining == 0 {
		var extra [1]byte
		n, err := r.source.Read(extra[:])
		if n == 0 && err == io.EOF {
			r.eof.Store(true)
			return 0, io.EOF
		}
		r.cancel()
		return 0, errors.New("Kubernetes staging input exceeded declared size")
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.source.Read(p)
	r.remaining -= int64(n)
	if err != nil {
		if err == io.EOF && r.remaining == 0 {
			r.eof.Store(true)
		} else {
			r.cancel()
		}
	}
	return n, err
}

func (c *Controller) gateExec(ctx context.Context, pod kubeMetadata, verify func(context.Context) error, source io.Reader,
	size int64, ack string, args ...string) error {
	if !ValidPodUID(pod.UID) || !dnsLabel.MatchString(pod.Name) || pod.Namespace != c.spec.Namespace {
		return errors.New("invalid Kubernetes helper workload identity")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	handshake := time.AfterFunc(15*time.Second, cancel)
	defer handshake.Stop()
	token, err := c.readBearer(ctx)
	if err != nil || !validBearer(token) {
		return errors.New("Kubernetes API credential unavailable")
	}
	query := url.Values{"container": {"workload"}, "stdin": {"true"}, "stdout": {"true"}, "stderr": {"true"},
		"tty": {"false"}, "command": append([]string{gatePath}, args...)}
	// Explicit no-proxy callback: client-go otherwise defaults to the ambient
	// proxy. Its websocket negotiator uses one RoundTrip (no redirects) and
	// NewWebSocketExecutor negotiates v5 only, including stdin CLOSE framing.
	executor, err := remotecommand.NewWebSocketExecutor(&rest.Config{
		TLSClientConfig: rest.TLSClientConfig{CAData: c.caPEM},
		BearerToken:     token,
		Proxy:           func(*http.Request) (*url.URL, error) { return nil, nil },
	}, http.MethodGet, c.origin+c.pods()+"/"+pod.Name+"/exec?"+query.Encode())
	if err != nil {
		return errors.New("cannot initialize Kubernetes v5 helper transport")
	}
	uid := "SOURCELAB-POD-UID " + pod.UID + "\n"
	transcript := &gateTranscript{expected: uid + ack, uidLength: len(uid), ready: make(chan struct{}), cancel: cancel}
	input := &boundGateInput{ctx: ctx, cancel: cancel, ready: transcript.ready, verify: verify, source: source, remaining: size, beforeInput: func() { handshake.Stop() }}
	transcript.inputEOF = &input.eof
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: input, Stdout: transcript, Stderr: quietGate{cancel}})
	// Never echo a remote status body or stream text. A helper must both read
	// stdin until EOF and explicitly acknowledge its committed operation.
	if err != nil || ctx.Err() != nil || !input.eof.Load() || !transcript.complete() {
		return errors.New("Kubernetes v5 helper did not complete the verified operation")
	}
	return nil
}
