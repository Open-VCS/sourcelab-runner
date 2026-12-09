package runner

import (
	"context"
	"errors"
	"strings"

	"github.com/Open-VCS/sourcelab-runner/internal/kubernetesexecutor"
)

const kubernetesWorkloadArch = "amd64"

type KubernetesConfig struct {
	APIOrigin        string `toml:"api_origin"`
	CAFile           string `toml:"ca_file"`
	TokenFile        string `toml:"token_file"`
	Namespace        string `toml:"namespace"`
	ServiceAccount   string `toml:"service_account"`
	RuntimeClass     string `toml:"runtime_class"`
	NodePool         string `toml:"node_pool"`
	EphemeralMiB     int    `toml:"ephemeral_mib"`
	TempMiB          int    `toml:"temp_mib"`
	SourceArchiveMiB int    `toml:"source_archive_mib"`
	SourceFileMiB    int    `toml:"source_file_mib"`
	SourceEntries    int    `toml:"source_entries"`
}

func (c Config) kubernetesExecutor() bool { return c.Executor == "kubernetes" }

func (c Config) kubernetesJobSpec() kubernetesexecutor.Config {
	k := c.Kubernetes
	return kubernetesexecutor.Config{
		Namespace: k.Namespace, ServiceAccount: k.ServiceAccount, RuntimeClass: k.RuntimeClass, NodePool: k.NodePool, Image: c.Image,
		MilliCPU: c.CPUs * 1000, MemoryMiB: c.MemoryMiB, EphemeralMiB: k.EphemeralMiB, WorkMiB: c.WorkMiB,
		ArtifactsMiB: 1, TempMiB: k.TempMiB, DeadlineSeconds: c.TimeoutSeconds, FinishedTTLSeconds: 300,
	}
}
func (c Config) kubernetesLimits() kubernetesexecutor.SourceLimits {
	return kubernetesexecutor.SourceLimits{ArchiveBytes: int64(c.Kubernetes.SourceArchiveMiB) << 20, FileBytes: int64(c.Kubernetes.SourceFileMiB) << 20, Entries: c.Kubernetes.SourceEntries}
}
func (c Config) validateKubernetesConfig() error {
	k := c.Kubernetes
	if !c.sharedJobs() || !c.RepositoryPipeline || c.DockerBinary != "" || c.DockerSocket != "" || c.ArtifactMiB != 0 || c.PublishLogs || c.PublishArtifacts || k == nil {
		return errors.New("executor = kubernetes requires a shared HTTPS worker without Docker or managed output")
	}
	if strings.HasSuffix(c.Image, "@sha256:"+strings.Repeat("0", 64)) {
		return errors.New("set the approved Kubernetes workload image digest")
	}
	if !origin(k.APIOrigin, "https", false) || !cleanConfigPath(k.CAFile) || !cleanConfigPath(k.TokenFile) || k.CAFile == k.TokenFile ||
		k.TokenFile == c.RunnerToken || k.TokenFile == c.CAFile {
		return errors.New("Kubernetes requires an HTTPS API origin and separate absolute controller token and CA files")
	}
	if k.SourceFileMiB < 1 || k.SourceFileMiB >= c.WorkMiB || k.SourceArchiveMiB <= k.SourceFileMiB || k.SourceArchiveMiB > 65536 ||
		k.SourceEntries < 1 || k.SourceEntries > 1_000_000 {
		return errors.New("Kubernetes requires bounded source archive, file and entry limits within the work volume budget")
	}
	_, err := kubernetesexecutor.JobRequest(c.kubernetesJobSpec(), "00000000000000000000000000000001")
	return err
}

func (c Config) setupKubernetes(ctx context.Context) (*kubernetesBackend, error) {
	if !c.kubernetesExecutor() {
		return nil, nil
	}
	// These file capabilities originate from root-managed provisioning. Reject
	// symlinks/default projected Kubernetes tokens and non-private files.
	k := c.Kubernetes
	ca, err := readKubeCredential(k.CAFile, 128<<10)
	if err != nil {
		return nil, errors.New("cannot read private Kubernetes API CA")
	}
	api := kubernetesexecutor.APIConfig{Origin: k.APIOrigin, CAPEM: ca, ReadBearer: func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		raw, err := readKubeCredential(k.TokenFile, 8194)
		if err != nil {
			return "", errors.New("cannot read private Kubernetes controller bearer")
		}
		return trimKubeBearer(raw), nil
	}}
	controller, err := newKubernetesBackend(api, c.kubernetesJobSpec(), c.kubernetesLimits())
	if err != nil {
		return nil, err
	}
	if err := controller.controller.(*kubernetesexecutor.Controller).CheckStartup(ctx, kubernetesWorkloadArch); err != nil {
		return nil, err
	}
	controller.ready = true
	return controller, nil
}
