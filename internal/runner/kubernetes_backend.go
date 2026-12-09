package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/Open-VCS/sourcelab-runner/internal/kubernetesexecutor"
)

type immutableKubernetesExecutor interface {
	RunStaged(context.Context, *kubernetesexecutor.StagedSource, kubernetesexecutor.LeaseCheck) (kubernetesexecutor.JobResult, error)
}

// kubernetesBackend is bound only by trusted integration/test harnesses.
// Do not expose it as a worker claim or install option until the same server
// accepts Kubernetes claims and validates the corresponding scope end-to-end.
type kubernetesBackend struct {
	controller immutableKubernetesExecutor
	limits     kubernetesexecutor.SourceLimits
	ready      bool
}

func newKubernetesBackend(api kubernetesexecutor.APIConfig, spec kubernetesexecutor.Config, limits kubernetesexecutor.SourceLimits) (*kubernetesBackend, error) {
	if limits.FileBytes < 0 || limits.FileBytes >= int64(spec.WorkMiB)<<20 || limits.ArchiveBytes < 1024 ||
		limits.ArchiveBytes > 64<<30 || limits.FileBytes > limits.ArchiveBytes-1024 || limits.Entries <= 0 || limits.Entries > 1_000_000 {
		return nil, errors.New("Kubernetes staged source budgets must fit within the operator's workload")
	}
	controller, err := kubernetesexecutor.NewController(api, spec)
	if err != nil {
		return nil, err
	}
	return &kubernetesBackend{controller: controller, limits: limits}, nil
}

func (s *service) eligibleKubernetesJob(j job) bool {
	return s.c.sharedJobs() && s.c.RepositoryPipeline && s.c.ArtifactMiB == 0 && j.OutputCapability == "" &&
		uuidID(j.ID) && uuidID(j.Lease) && validJobRepository(s.c, j) && hexID(j.Branch, 32) && hexID(j.Revision, 64)
}

func (s *service) buildKubernetes(ctx context.Context, j job, checkout, scratch string, log io.Writer) error {
	if s.kubernetes == nil || s.kubernetes.controller == nil || !s.eligibleKubernetesJob(j) {
		return errors.New("Kubernetes backend requires an eligible exact shared repository lease")
	}
	// Checkout verification and deletion of the credential tmpfs are complete
	// before this call. Archive only that checkout, never the parent workspace.
	if filepath.Clean(filepath.Dir(checkout)) != filepath.Clean(scratch) {
		return errors.New("Kubernetes checkout is not the verified build workspace")
	}
	if _, err := repositoryPipelineCommand(checkout); err != nil {
		return err
	}
	spool, err := os.MkdirTemp(scratch, "source-")
	if err != nil {
		return errors.New("could not create private Kubernetes staging workspace")
	}
	defer os.RemoveAll(spool)
	staged, err := kubernetesexecutor.StageSource(ctx, checkout, spool, s.kubernetes.limits)
	if err != nil {
		return err
	}
	defer staged.Close()
	var lostLease atomic.Bool
	lease := func(ctx context.Context) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.callJobAPI(ctx, "heartbeat", j.ID, j.Lease, "", nil); err != nil {
			lostLease.Store(true)
			return errJobLeaseLost
		}
		return ctx.Err()
	}
	result, err := s.kubernetes.controller.RunStaged(ctx, staged, lease)
	if err != nil {
		if lostLease.Load() && !errors.Is(err, kubernetesexecutor.ErrCleanupUnverified) {
			return errJobLeaseLost
		}
		return err
	}
	if _, err := log.Write(result.Logs); err != nil {
		return errors.New("could not write Kubernetes workload log")
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("Kubernetes workload exited with status %d", result.ExitCode)
	}
	return nil
}

// StagedKubernetesPipeline resolves the same pinned pipeline format supported
// by the Docker worker. Only the fixed gate binary calls it inside the Pod.
func StagedKubernetesPipeline(checkout string) ([]string, error) {
	return repositoryPipelineCommand(checkout)
}
