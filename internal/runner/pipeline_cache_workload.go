package runner

const pipelineCacheCapture = "pipeline-cache.capture"

// The container only gets a read-only view of a verified input copy and a
// private, bounded cache tmpfs. No host directory accepts build writes.
type pipelineCacheWorkload struct {
	input string
}

func cacheWorkloadScript(hasInput bool) string {
	const build = `result=0; "$@" >&2 || result=$?; if [ "$result" -eq 0 ]; then tar -C /cache -cf - . || :; fi; exit "$result"`
	if hasInput {
		// . and .. are not matched; cover normal and hidden entries if staging
		// fails so the build does not use a partially seeded cache.
		return `if ! cp -R /cache-seed/. /cache; then rm -rf /cache/* /cache/.[!.]* /cache/..?*; fi; ` + build
	}
	return build
}
