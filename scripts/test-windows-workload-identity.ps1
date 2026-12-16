# Run only in a disposable, same-repository Windows CI VM.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$TestBinary,
    [string]$InstalledRunner,
    [string]$Lore,
    [string]$LoreServer
)

$ErrorActionPreference = 'Stop'
if (-not $IsWindows -or $env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted') {
    throw 'Windows workload identity proof requires a disposable GitHub-hosted Windows runner.'
}
$endToEnd = -not [string]::IsNullOrWhiteSpace($InstalledRunner)
if ($endToEnd -ne (-not [string]::IsNullOrWhiteSpace($Lore)) -or
    $endToEnd -ne (-not [string]::IsNullOrWhiteSpace($LoreServer))) {
    throw 'Provide the installed Runner, Lore CLI, and Lore server together.'
}
$testName = if ($endToEnd) { 'TestOfficialLoreDedicatedWindowsRunner' } else { 'TestDedicatedWindowsWorkload' }
$paths = if ($endToEnd) {
    $values = @($InstalledRunner, $Lore, $LoreServer)
    foreach ($entry in $values) {
        if (-not [IO.Path]::IsPathFullyQualified($entry) -or -not (Test-Path -LiteralPath $entry -PathType Leaf)) {
            throw 'The Windows integration executable paths must refer to existing absolute files.'
        }
    }
    $values
} else { @() }
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'The disposable fixture requires local administrator access to provision a non-admin test account.'
}
$nonce = [Guid]::NewGuid().ToString('N')
$root = Join-Path $env:RUNNER_TEMP "sourcelab-identity-$nonce"
$account = "slw" + $nonce.Substring(0,12)
$task = "SourceLabRunnerIdentity-$nonce"
$policyBackup = Join-Path $root 'restore.inf'
$policy = Join-Path $root 'batch.inf'
$database = Join-Path $root 'policy.sdb'
$runtime = Join-Path $root 'work'
$restoreRights = $false
$userCreated = $false
$taskCreated = $false

function Invoke-SecurityPolicy([string]$Config) {
    secedit.exe /configure /db $database /cfg $Config /areas USER_RIGHTS /quiet
    if ($LASTEXITCODE -ne 0) { throw 'Could not apply the disposable batch-logon policy.' }
}

New-Item -ItemType Directory -Path $root | Out-Null
try {
    # Only SYSTEM and Administrators can read the test worker's transient password.
    icacls.exe $root /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Could not make the test fixture directory private.' }
    New-Item -ItemType Directory -Path $runtime | Out-Null
    # The test itself controls ACLs for its fixture files. Do not allow the fixture account into this root.
    $password = 'Sl9!' + [Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(24))
    New-LocalUser -Name $account -Password (ConvertTo-SecureString $password -AsPlainText -Force) | Out-Null
    $userCreated = $true
    $sid = (Get-LocalUser -Name $account).SID.Value
    secedit.exe /export /cfg $policyBackup /areas USER_RIGHTS /quiet
    if ($LASTEXITCODE -ne 0) { throw 'Could not snapshot the disposable account policy.' }
    $original = Get-Content -LiteralPath $policyBackup -Raw
    $batchRule = [regex]::new('(?im)^(SeBatchLogonRight\s*=)[ \t]*([^\r\n]*)')
    if ($batchRule.IsMatch($original)) {
        $updated = $batchRule.Replace($original, {
            param($m)
            $grants = $m.Groups[2].Value.Trim()
            $m.Groups[1].Value + ' ' + $(if ($grants) { "$grants,*$sid" } else { "*$sid" })
        }, 1)
    } else {
        $header = [regex]::new('(?im)^\[Privilege Rights\][ \t]*\r?$')
        if (-not $header.IsMatch($original)) { throw 'The exported policy does not contain user rights.' }
        $updated = $header.Replace($original, "[Privilege Rights]`r`nSeBatchLogonRight = *$sid", 1)
        # A missing grant is restored explicitly; importing an absent entry would not clear it.
        $restore = $header.Replace($original, "[Privilege Rights]`r`nSeBatchLogonRight =", 1)
        Set-Content -LiteralPath $policyBackup -Value $restore -Encoding Unicode
    }
    Set-Content -LiteralPath $policy -Value $updated -Encoding Unicode
    $restoreRights = $true
    Invoke-SecurityPolicy $policy

    Set-Content -LiteralPath (Join-Path $root 'login.txt') -Value $account,$password -Encoding ascii
    $password = $null
    @{ Test = $testName; EndToEnd = $endToEnd; Executables = @($paths) } |
        ConvertTo-Json -Compress | Set-Content -LiteralPath (Join-Path $root 'fixture.json') -Encoding utf8
    Copy-Item -LiteralPath $TestBinary -Destination (Join-Path $root 'runner.test.exe')
    $invoke = Join-Path $root 'invoke.ps1'
    @'
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$login = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'login.txt')
$env:SOURCELAB_WINDOWS_TEST_WORKER = $login[0]
$env:SOURCELAB_WINDOWS_TEST_PASSWORD = $login[1]
$env:TMP = Join-Path $PSScriptRoot 'work'
$env:TEMP = $env:TMP
$fixture = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'fixture.json') -Raw | ConvertFrom-Json
$testTimeout = '25s'
if ($fixture.EndToEnd) {
    $passwordFile = Join-Path $PSScriptRoot 'worker-password.txt'
    Set-Content -LiteralPath $passwordFile -Value $login[1] -Encoding ascii
    $env:SOURCELAB_TEST_WINDOWS_RUNNER = '1'
    $env:SOURCELAB_TEST_WINDOWS_RUNNER_EXE = $fixture.Executables[0]
    $env:SOURCELAB_TEST_LORE = $fixture.Executables[1]
    $env:SOURCELAB_TEST_LORESERVER = $fixture.Executables[2]
    $env:SOURCELAB_TEST_WINDOWS_WORKER_ACCOUNT = $login[0]
    $env:SOURCELAB_TEST_WINDOWS_WORKER_PASSWORD_FILE = $passwordFile
    $testTimeout = '6m'
}
$binary = Join-Path $PSScriptRoot 'runner.test.exe'
& $binary ("-test.run=^" + $fixture.Test + '$') '-test.v' "-test.timeout=$testTimeout" *> (Join-Path $PSScriptRoot 'proof.log')
$code = $LASTEXITCODE
Remove-Item Env:SOURCELAB_WINDOWS_TEST_PASSWORD
Set-Content -LiteralPath (Join-Path $PSScriptRoot 'exit.txt') -Value $code -Encoding ascii
exit $code
'@ | Set-Content -LiteralPath $invoke -Encoding utf8

    $pwsh = (Get-Process -Id $PID).Path
    $action = New-ScheduledTaskAction -Execute $pwsh -Argument "-NoLogo -NoProfile -NonInteractive -File `"$invoke`"" -WorkingDirectory $root
    # The service-equivalent CI test process needs documented launch rights.
    # The workload must still run as the distinct, non-admin local account.
    $system = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Minutes 8)
    Register-ScheduledTask -TaskName $task -Action $action -Principal $system -Settings $settings | Out-Null
    $taskCreated = $true
    Start-ScheduledTask -TaskName $task
    $exitPath = Join-Path $root 'exit.txt'
    $giveUp = [DateTime]::UtcNow.AddSeconds($(if ($endToEnd) { 420 } else { 75 }))
    while (-not (Test-Path -LiteralPath $exitPath -PathType Leaf) -and [DateTime]::UtcNow -lt $giveUp) {
        Start-Sleep -Milliseconds 250
    }
    $logPath = Join-Path $root 'proof.log'
    if (Test-Path -LiteralPath $logPath -PathType Leaf) { Get-Content -LiteralPath $logPath }
    if (-not (Test-Path -LiteralPath $exitPath -PathType Leaf)) {
        $code = (Get-ScheduledTaskInfo -TaskName $task).LastTaskResult
        throw "Windows workload test did not report an exit status (scheduled task result: $code)."
    }
    if ((Get-Content -LiteralPath $exitPath -Raw).Trim() -ne '0' -or
        -not (Select-String -LiteralPath $logPath -Pattern ("^--- PASS: " + $testName + " ") -Quiet)) {
        throw 'Windows workload identity test did not pass.'
    }
} finally {
    if ($taskCreated) {
        Stop-ScheduledTask -TaskName $task -ErrorAction SilentlyContinue
        Unregister-ScheduledTask -TaskName $task -Confirm:$false
    }
    try {
        if ($restoreRights) { Invoke-SecurityPolicy $policyBackup }
    } finally {
        if ($userCreated) { Remove-LocalUser -Name $account }
        Remove-Item -LiteralPath $root -Recurse -Force
    }
}
