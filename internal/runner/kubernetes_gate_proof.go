package runner

// StagedKubernetesPipeline resolves the same pinned pipeline format supported
// by the Docker worker. Only the fixed gate binary calls it inside the Pod.
func StagedKubernetesPipeline(checkout string) ([]string, error) {
	return repositoryPipelineCommand(checkout)
}
