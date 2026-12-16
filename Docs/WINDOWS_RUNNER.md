# Dedicated Windows Runner

Use the Windows AMD64 package on a dedicated Windows host or VM. It includes
the Runner and the exact official Lore CLI. This executor polls SourceLab over
HTTPS with a repository runner credential. It executes one operator-selected
tool under a separate, standard local Windows account; it does not execute
repository-supplied pipeline commands or accept shared or pooled jobs.

1. Verify the ZIP against its published SHA-256, extract it, and run
   `Install.ps1` as an administrator. It installs a verified version side by
   side in Program Files. It does not replace a running version or write
   credentials.
2. Provision a supervisor account and a distinct, non-admin local worker
   account with **Log on as a batch job**. The supervisor needs the Windows
   rights to start a process with the worker's primary token. Do not grant
   those rights to the worker. Use a dedicated machine or VM; process Jobs
   provide resource limits and cleanup, not a tenant sandbox.
3. Store `runner.toml`, the repository Runner token, the read-only Lore token
   and the worker password in supervisor-private paths. Set ACLs to permit
   only the supervisor, SYSTEM and Administrators. There must be no broader
   allow rule on credential files. The state and work roots must already
   exist on local storage and have protected ACLs. Keep them separate and
   do not store credentials, executables or project data under the disposable
   work root. Give the worker read and execute access to the specific
   operator program; it must not be able to modify that program.
4. Start the installed `sourcelab-runner.exe` under the supervisor account.
   The default config is `SourceLab Runner\runner.toml` under ProgramData;
   use `-config` for a different absolute path. If registering it with Windows
   Service Control Manager, use the service name `SourceLabRunner` and
   register the corresponding Application Event Log source beforehand.
   The service only reports Running after it validates the native worker.

Example TOML (replace every path, URL, account, and repository ID):

```toml
executor = "windows-native"
trigger = "server_jobs"
sourcelab_url = "https://code.example.com"
lore_url = "lores://lore.example.com:41337/native-repository"
repository_id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
lore_repository_id = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
state_directory = 'C:\Runner\state'
lore_binary = 'C:\Program Files\SourceLab Runner\0.1.0\bin\lore.exe'
lore_token_file = 'C:\Runner\secrets\lore-token'
runner_token_file = 'C:\Runner\secrets\runner-token'
command = ['C:\Runner\tools\build.exe']
timeout_seconds = 900
memory_mib = 4096
cpus = 2
work_mib = 0

[windows_native]
worker_account = "build-worker"
worker_password_file = 'C:\Runner\secrets\worker-password'
work_directory = 'D:\RunnerWork'
checkout_mib = 2048
```

The command runs with the job's exact pinned checkout as its working
directory, no native checkout metadata, and a minimal environment. Use an
operator-controlled build program that does not infer commands from untrusted
input. The copy cap limits the incoming checkout, not the amount a running job
can write. Provision a dedicated bounded work volume separately. Use the
Linux Docker or Kubernetes executor for modes where this native executor does
not support the required features.
