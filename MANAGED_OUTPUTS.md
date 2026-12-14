# Optional SourceLab job logs and artifacts

After upgrading SourceLab to a release that advertises managed job outputs,
add either setting to the standalone runner's TOML and restart the runner:

```toml
publish_logs = true
publish_artifacts = true
```

Both default to false. They work in `server_jobs` mode, or with a
compatible SourceLab server and a repository-scoped Linux Docker runner
configured with `trigger = "server_shared_jobs"` and
`repository_pipeline = true` for explicitly parallel version 2 pipelines.
Parallel jobs with managed CI/CD variables cannot publish output. Check
**View jobs** on the Pipelines page after each job finishes; these settings
do not enable live log streaming or pass artifacts to later jobs.
`publish_artifacts` also requires local artifact collection (`artifact_mib`
and `artifact_retained_mib`; see the README). The runner sends the last 64 KiB of a
log and at most 4 MiB of the normalized artifact archive, only to the assigned
forge and only for that job's matching lease. The runner retains its local
copies under the existing rules. A transfer or size-limit failure is logged
locally without misreporting the build result. A forge that does not advertise
this capability receives neither logs nor artifacts.

Only repository administrators can download the retained output. Output is
untrusted, may contain proprietary material or values printed by your build,
and is not a safe substitute for secret redaction. Opt in only if sending the
output to that repository's administrators is appropriate.
