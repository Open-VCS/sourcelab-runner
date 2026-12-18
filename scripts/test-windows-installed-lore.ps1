# Called only by the disposable Windows package test, after its clean install.
param([Parameter(Mandatory)][string] $Install, [Parameter(Mandatory)][string] $TempRoot,
      [Parameter(Mandatory)][string] $ExpandedPackage)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$root = Join-Path $TempRoot 'configuration test'
$state = Join-Path $root 'state'
$null = New-Item -ItemType Directory -Path $root,$state
$sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
foreach ($dir in @($root,$state)) {
    icacls.exe $dir /inheritance:r /grant:r "*${sid}:(OI)(CI)F" '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Could not prepare private disposable Runner state.' }
}
$config = Join-Path $root 'runner.toml'
$token = Join-Path $root 'fixture-token'
[IO.File]::WriteAllText($token,('x' * 40))
$utf8 = [Text.UTF8Encoding]::new($false)
function Assert-Startup([string] $VersionDirectory, [string] $LoreSetting, [string] $Expected) {
    # A deliberately absent work root stops intake *after* executing the real
    # pinned Lore version check. No worker, service, network or job is needed.
    $text = @"
executor = "windows-native"
trigger = "server_jobs"
sourcelab_url = "https://fixture.invalid"
lore_url = "lores://fixture.invalid/repo"
repository_id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
lore_repository_id = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
state_directory = '$state'
$LoreSetting
lore_token_file = '$token'
runner_token_file = '$token'
command = ['$root\operator.exe']
[windows_native]
worker_account = "fixture-worker"
worker_password_file = '$root\missing-worker'
work_directory = '$root\missing-work'
checkout_mib = 1
"@
    [IO.File]::WriteAllText($config,$text,$utf8)
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = Join-Path $VersionDirectory 'bin/sourcelab-runner.exe'
    $info.ArgumentList.Add('-config')
    $info.ArgumentList.Add($config)
    $info.UseShellExecute = $false
    $info.RedirectStandardError = $true
    $proc = [Diagnostics.Process]::Start($info)
    try {
        $output = $proc.StandardError.ReadToEndAsync()
        if (-not $proc.WaitForExit(15000)) { $proc.Kill($true); throw 'Installed Runner configuration test timed out.' }
        $message = $output.GetAwaiter().GetResult()
        if ($proc.ExitCode -ne 1 -or -not $message.Contains($Expected)) {
            throw "Unexpected Runner startup result: $($proc.ExitCode): $message"
        }
    } finally { $proc.Dispose() }
}
Assert-Startup $Install '' 'workspace root must exist'
Assert-Startup $Install 'lore_binary = ""' 'paths must be clean absolute paths'
Assert-Startup $Install "lore_binary = '$root\retired\lore.exe'" 'pinned stock Lore CLI could not be started'
# There is no previous published version yet. Exercise the actual installer
# twice with the same verified binary payload under distinct version IDs.
$other = Join-Path $TempRoot 'second package'
Copy-Item -LiteralPath $ExpandedPackage -Destination $other -Recurse
$versionPath = Join-Path $other 'VERSION'
$testVersion = '0.0.0-qualification.' + [Guid]::NewGuid().ToString('N')
[IO.File]::WriteAllText($versionPath,"$testVersion`n",$utf8)
$digest = (Get-FileHash -LiteralPath $versionPath -Algorithm SHA256).Hash.ToLowerInvariant()
$manifest = Join-Path $other 'SHA256SUMS'
$entries = (Get-Content -LiteralPath $manifest) -creplace '^[a-f0-9]{64}  VERSION$',"$digest  VERSION"
[IO.File]::WriteAllText($manifest,($entries -join "`n") + "`n",$utf8)
$otherInstall = & (Join-Path $other 'Install.ps1')
Assert-Startup $otherInstall '' 'workspace root must exist'
# Move only the unique test version this helper just created. Never modify
# the caller's candidate installation.
$lore = Join-Path $otherInstall 'bin/lore.exe'
[IO.File]::Move($lore,"$lore.away")
try {
    Assert-Startup $otherInstall '' 'no regular bundled lore.exe'
    Assert-Startup $Install '' 'workspace root must exist'
    # Wrong bytes at the expected location must not be executed, even if
    # they carry a version-looking name. Restore only our test file below.
    [IO.File]::WriteAllText($lore,'test fixture, not executable',$utf8)
    try { Assert-Startup $otherInstall '' 'does not match this Windows Runner package' }
    finally { [IO.File]::Delete($lore) }
} finally {
    [IO.File]::Move("$lore.away",$lore)
}
Write-Host 'Installed Runner selected its own pinned Lore and refused empty, stale explicit, and missing paths.'
