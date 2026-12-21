package runner

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Open-VCS/sourcelab-runner/internal/kubernetesexecutor"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type nativeExecutor interface {
	// start verifies the separately authenticated worker and establishes any
	// host quota and process limits before any SourceLab job is claimed.
	start(context.Context, Config) error
	build(context.Context, Config, job, string, io.Writer) error
	recoverInterrupted(Config, job) error
}

type service struct {
	c      Config
	q      *queue
	client *http.Client
	wake   chan struct{}
	logger *log.Logger
	now    func() time.Time

	// Tests may substitute a disposable build executor; the production
	// listener always uses the fixed Docker policy.
	build                func(context.Context, Config, job, string, io.Writer) error
	kubernetes           *kubernetesBackend
	native               nativeExecutor
	variablesV1          bool
	dagUnsupported       bool
	dagOutputUnsupported bool
}

func serve(ctx context.Context, c Config, logger *log.Logger) error {
	return serveWithNative(ctx, c, logger, nil, nil)
}

func serveWithNative(ctx context.Context, c Config, logger *log.Logger, native nativeExecutor, ready func()) error {
	if os.Geteuid() == 0 {
		return errors.New("run SourceLab worker as a dedicated non-root account")
	}
	if err := c.validate(); err != nil {
		return err
	}
	if c.nativeWindowsExecutor() != (native != nil) {
		return errors.New("native Windows Runner requires a separately provisioned executor")
	}
	if c.sharedJobs() {
		if err := validateCredentialRoot(c.CheckoutCredentialDirectory); err != nil {
			return err
		}
	} else if _, err := readSecret(c.LoreToken, 4096); err != nil {
		return fmt.Errorf("native read credential: %w", err)
	}
	var jobTokenErr error
	if c.serverJobs() {
		_, jobTokenErr = c.readRunnerToken()
	} else {
		_, jobTokenErr = readSecret(c.StatusToken, 4096)
	}
	if jobTokenErr != nil {
		return fmt.Errorf("job or status credential: %w", jobTokenErr)
	}
	if !c.pollsLore() && !c.serverJobs() {
		if _, err := readSecret(c.WebhookSecret, 256); err != nil {
			return fmt.Errorf("webhook credential: %w", err)
		}
	}
	client, err := statusClient(c.CAFile)
	if err != nil {
		return err
	}
	q, err := openQueue(c)
	if err != nil {
		return err
	}
	defer q.lock.Close()
	if err := checkLoreVersion(ctx, c); err != nil {
		return err
	}
	var kube *kubernetesBackend
	if native != nil {
		if err := native.start(ctx, c); err != nil {
			return err
		}
	} else {
		kube, err = c.setupKubernetes(ctx)
		if err != nil {
			return err
		}
		if kube == nil {
			if err := checkDocker(ctx, c); err != nil {
				return err
			}
		}
	}
	s := &service{c: c, q: q, client: client, wake: make(chan struct{}, 1), logger: logger, now: time.Now, build: dockerBuild, kubernetes: kube, native: native}
	if native != nil {
		s.build = native.build
	}
	if native == nil && kube == nil && c.sharedJobs() {
		err := checkDockerVariables(ctx, c)
		s.variablesV1 = err == nil
		if err != nil {
			s.logger.Printf("Docker build image cannot prepare private CI variable inputs; variable jobs will not be claimed: %v", err)
		}
	}
	if c.serverJobs() {
		if ready != nil {
			ready()
		}
		s.logger.Print("SourceLab runner requesting jobs over outbound HTTPS")
		return s.work(ctx)
	}
	if c.pollsLore() {
		return s.servePoll(ctx)
	}
	ln, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return err
	}
	return s.serve(ctx, ln)
}

func (s *service) serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", s.receive)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 8 << 10}
	api, worker := make(chan error, 1), make(chan error, 1)
	go func() { api <- server.Serve(ln) }()
	go func() { worker <- s.work(ctx) }()
	s.logger.Printf("runner listening on %s", ln.Addr())
	var err error
	waitWorker := true
	select {
	case <-ctx.Done():
	case err = <-api:
	case err = <-worker:
		waitWorker = false
	}
	cancel()
	shutdown, done := context.WithTimeout(context.Background(), 12*time.Second)
	defer done()
	err = errors.Join(err, server.Shutdown(shutdown))
	if waitWorker {
		err = errors.Join(err, <-worker)
	}
	return err
}

func (s *service) receive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	secret, err := readSecret(s.c.WebhookSecret, 256)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	now := s.now().UTC()
	e, err := authenticate(r, now, s.c, secret)
	switch {
	case errors.Is(err, errWebhookAuth):
		w.WriteHeader(http.StatusUnauthorized)
	case errors.Is(err, errWebhookScope):
		w.WriteHeader(http.StatusForbidden)
	case err != nil:
		w.WriteHeader(http.StatusBadRequest)
	case e.Event == "ping" || !slices.Contains(s.c.Branches, e.Branch.ID):
		w.WriteHeader(http.StatusNoContent)
	default:
		err := s.q.enqueue(e, now)
		switch {
		case errors.Is(err, errWebhookShape):
			w.WriteHeader(http.StatusBadRequest)
		case err != nil:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			select {
			case s.wake <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusAccepted)
		}
	}
}

func statusClient(ca string) (*http.Client, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca != "" {
		cert, err := os.ReadFile(ca)
		if err != nil || len(cert) > 4<<20 {
			return nil, errors.New("cannot read bounded TLS trust bundle")
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(cert) {
			return nil, errors.New("invalid TLS trust bundle")
		}
		config.RootCAs = roots
	}
	transport := &http.Transport{TLSClientConfig: config, TLSHandshakeTimeout: 5 * time.Second, MaxResponseHeaderBytes: 16 << 10}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

func (s *service) work(ctx context.Context) error {
	for ctx.Err() == nil {
		j, ok := s.q.next(s.now())
		if !ok {

			if s.c.serverJobs() {
				err := s.claim(ctx)
				if errors.Is(err, errWorkerRevoked) {
					return err
				}
				if err == nil {
					continue
				}
				if !errors.Is(err, errNoServerJob) && ctx.Err() == nil {
					s.logger.Print("SourceLab job claim unavailable; retrying")
				}
			}
			delay := time.Second
			if s.c.serverJobs() {
				delay = 3 * time.Second
			}
			select {
			case <-ctx.Done():
			case <-s.wake:
			case <-time.After(delay):
			}
			continue
		}
		now := s.now().UTC()
		switch j.State {
		case "queued":
			j.State, j.Updated = "building", now
			if err := s.q.replace(j); err != nil {
				return err
			}
			var fatalErr error
			if s.c.serverJobs() {
				j.Result, j.Message, fatalErr = s.executeLeased(ctx, &j)
			} else {
				j.Result, j.Message, fatalErr = s.execute(ctx, &j)
			}
			if fatalErr != nil {
				return fatalErr
			}
			j.State, j.Updated = "reporting", s.now().UTC()
		case "building":
			if s.kubernetes != nil {
				return kubernetesexecutor.ErrCleanupUnverified
			}
			// A former process may have launched a container but cannot
			// prove the exit result. Do not claim success or re-run it.
			if s.native != nil {
				if err := s.native.recoverInterrupted(s.c, j); err != nil {
					return err
				}
			} else if err := dockerCleanup(s.c, containerName(s.c.StateDirectory, j.ID)); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(s.q.dir, j.key()+artifactSuffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.RemoveAll(s.supervisorScratch(j)); err != nil {
				return err
			}
			if s.native != nil {
				// Recover interrupted checkouts written before the short
				// Windows scratch name was introduced.
				if err := os.RemoveAll(filepath.Join(s.q.dir, j.key()+".work")); err != nil {
					return err
				}
			}
			j.Result, j.Message, j.State, j.Updated = "cancelled", "Runner interrupted before recording a build result", "reporting", now
		case "reporting":
			if s.c.serverJobs() {
				s.reportServerJob(ctx, &j, now)
			} else {
				s.report(ctx, &j, now)
			}
		}
		if err := s.q.replace(j); err != nil {
			return err
		}
		if j.terminal() {
			s.logger.Printf("runner delivery %s revision %s: %s (%s)", j.ID, j.Revision, j.State, j.Result)
		}
	}
	return nil
}

// A dedicated job can include the server's legacy optional output
// advertisement even when this worker cannot upload outputs. Unknown
// capabilities and shared-job fields still fail closed.
func dedicatedWindowsJob(c Config, j job) bool {
	return (j.RepositoryID == "" || j.RepositoryID == c.RepositoryID) &&
		(j.NativeID == "" || j.NativeID == c.LoreRepositoryID) &&
		validPipelineAssignment(c, j) && (j.PipelineProtocol == "" || c.windowsPipeline()) &&
		j.VariablesVersion == 0 && j.CacheKeyDigest == "" &&
		(j.OutputCapability == "" || j.OutputCapability == managedOutputCapability || c.windowsOutputs() && j.OutputCapability == windowsOutputProtocol)
}

// Leave room for native credential-store and checkout descendants on Windows,
// without reducing lease uniqueness or changing the private state root.
func (s *service) supervisorScratch(j job) string {
	if s.native != nil {
		return filepath.Join(s.q.dir, "checkout-"+hex.EncodeToString(stableID(j.key())))
	}
	return filepath.Join(s.q.dir, j.key()+".work")
}

func (s *service) execute(parent context.Context, j *job) (string, string, error) {
	if !s.c.serverJobs() && !slices.Contains(s.c.Branches, j.Branch) {
		return "cancelled", "Branch is no longer enabled in the runner", nil
	}
	if s.native != nil && !dedicatedWindowsJob(s.c, *j) {
		return "failure", "Windows dedicated worker rejected an unexpected job capability", nil
	}
	if s.kubernetes != nil && !s.eligibleKubernetesJob(*j) {
		return "failure", "Kubernetes backend rejected the job scope or immutable lease", nil
	}
	ctx, cancel := context.WithTimeout(parent, s.c.timeout())
	defer cancel()
	scratch := s.supervisorScratch(*j)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return "failure", "SourceLab runner could not create a build workspace", nil
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(scratch)
		}
	}()
	logfile, err := os.OpenFile(filepath.Join(s.q.dir, j.key()+".log"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "failure", "SourceLab runner could not open the local build log", nil
	}
	defer logfile.Close()
	_, _ = fmt.Fprintf(logfile, "Delivery: %s\nBranch: %s\nRevision: %s\n", j.ID, j.Branch, j.Revision)
	var out io.Writer = &boundedLog{w: logfile, n: maxLogSize}
	checkout, variables, err := s.checkOutJob(ctx, *j, scratch)
	if err != nil {
		_, _ = fmt.Fprintln(out, err)
		if ctx.Err() != nil {
			return "cancelled", "SourceLab runner timed out or stopped before completing the checkout", nil
		}
		return "failure", "SourceLab runner could not verify the exact Lore checkout", nil
	}
	if len(variables) > 0 {
		mask := newMaskedLog(out, variables)
		defer mask.Close()
		out = mask
	}
	buildConfig := s.c
	buildConfig.jobVariables = variables
	if j.PipelineProtocol != "" && !validPipelineAssignment(s.c, *j) {
		return "failure", "SourceLab runner rejected unsupported pipeline job mode", nil
	}
	if buildConfig.RepositoryPipeline && s.kubernetes == nil && s.native == nil {
		buildConfig.Command, err = pipelineCommandForJob(checkout, *j)
		if err != nil {
			_, _ = fmt.Fprintln(out, err)
			return "failure", "SourceLab runner rejected the pinned .sourcelab-ci.yml; see its local log", nil
		}
	}
	if j.CacheKeyDigest != "" {
		importPath, cacheErr := s.loadPipelineCache(ctx, *j, scratch)
		if cacheErr != nil {
			_, _ = fmt.Fprintln(out, "Runner: pipeline cache unavailable; using an empty cache")
		}
		buildConfig.jobCache = &pipelineCacheWorkload{input: importPath}
	}
	if s.kubernetes != nil {
		err = s.buildKubernetes(ctx, *j, checkout, scratch, out)
	} else {
		if len(variables) == 0 && s.c.PublishLiveLogs && validDAGManagedOutput(s.c, *j) {
			// The checkout is already verified and its separate credential
			// directory has been destroyed. Publish only during execution.
			liveCtx, stopLive := context.WithCancel(ctx)
			liveDone := make(chan struct{})
			go func(jobCopy job) {
				defer close(liveDone)
				s.publishLiveJobLog(liveCtx, jobCopy, 5*time.Second)
			}(*j)
			err = s.build(ctx, buildConfig, *j, checkout, out)
			stopLive()
			<-liveDone
		} else {
			err = s.build(ctx, buildConfig, *j, checkout, out)
		}
	}
	if errors.Is(err, kubernetesexecutor.ErrCleanupUnverified) {
		return "", "", err
	}
	if s.kubernetes != nil && errors.Is(err, errJobLeaseLost) {
		return "cancelled", "SourceLab could not confirm the Kubernetes job lease", nil
	}
	if errors.Is(err, errDockerCleanup) || (s.native != nil && isNativeCleanupFailure(err)) {
		cleanup = false
		return "", "", err
	}
	if ctx.Err() != nil {
		return "cancelled", "SourceLab runner timed out or stopped before completing the build", nil
	}
	if s.c.ArtifactMiB > 0 && (s.native == nil || err == nil) {
		var exportErr error
		if errors.Is(err, errArtifactExport) {
			exportErr = errArtifactExport
		} else {
			exportErr = s.q.retainArtifacts(ctx, s.c, j, scratch, s.now().UTC())
		}
		if exportErr != nil && ctx.Err() != nil {
			return "cancelled", "SourceLab runner timed out or stopped before retaining artifacts", nil
		}
		if exportErr != nil {
			_, _ = fmt.Fprintln(out, "Runner: artifact output rejected or unavailable")
			return "failure", "SourceLab runner could not retain artifact output; see its local log", nil
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(out, "Runner: isolated build exited unsuccessfully")
		return "failure", "SourceLab runner build failed; see its local log", nil
	}
	if buildConfig.jobCache != nil {
		if captured, captureErr := os.Open(filepath.Join(scratch, pipelineCacheCapture)); captureErr == nil {
			if cacheErr := s.savePipelineCache(ctx, *j, captured); cacheErr != nil {
				_, _ = fmt.Fprintln(out, "Runner: optional pipeline cache was not saved")
			}
			_ = captured.Close()
		}
		if ctx.Err() != nil {
			return "cancelled", "SourceLab runner timed out or stopped while saving the pipeline cache", nil
		}
	}
	return "success", "SourceLab runner build passed", nil
}

const maxReportAttempts = 6

func (s *service) report(ctx context.Context, j *job, now time.Time) {
	if !slices.Contains(s.c.Branches, j.Branch) {
		j.State, j.Updated, j.Message = "report_failed", now, "Branch is no longer enabled; report not sent"
		return
	}
	token, err := readSecret(s.c.StatusToken, 4096)
	if err != nil {
		j.State, j.Updated, j.Message = "report_failed", now, "Status credential unavailable; report not sent"
		return
	}
	body, err := json.Marshal(map[string]string{"repository_id": s.c.RepositoryID, "branch_id": j.Branch, "revision": j.Revision, "state": j.Result, "description": j.Message})
	if err != nil {
		j.State, j.Updated, j.Message = "report_failed", now, "Could not encode revision report"
		return
	}
	endpoint := strings.TrimRight(s.c.SourceLabURL, "/") + "/api/v1/ci/revision-status"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		j.State, j.Updated, j.Message = "report_failed", now, "Invalid revision report URL"
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	status, retryAfter := 0, 0
	resp, err := s.client.Do(req)
	if resp != nil {
		status = resp.StatusCode
		retryAfter, _ = strconv.Atoi(resp.Header.Get("Retry-After"))
		resp.Body.Close()
	}
	// Don't spend a retry on graceful shutdown.
	if ctx.Err() != nil {
		return
	}
	j.Attempts++
	j.Updated = now
	switch {
	case err == nil && status >= 200 && status < 300:
		j.State, j.Next = "reported", time.Time{}
	case j.Attempts < maxReportAttempts && (err != nil || status == 429 || status >= 500):
		seconds := 5 << (j.Attempts - 1)
		j.Next = now.Add(time.Duration(min(300, max(seconds, retryAfter))) * time.Second)
	default:
		j.State, j.Next = "report_failed", time.Time{}
		if status > 0 {
			j.Message = fmt.Sprintf("SourceLab did not accept revision report (HTTP %d)", status)
		} else {
			j.Message = "SourceLab unreachable while reporting revision status"
		}
	}
}
