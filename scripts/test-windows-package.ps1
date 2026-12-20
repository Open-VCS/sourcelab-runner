# Only run on a disposable Windows worker. Tests the actual packaged installer
# and binaries; a separate acceptance test must run a real installed CI job.
[CmdletBinding()]
param([Parameter(Mandatory)][string] $PackageDirectory)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$filename = 'sourcelab-runner-windows-amd64.zip'
$archive = Join-Path $PackageDirectory $filename
$expected = (Get-Content -LiteralPath "$archive.sha256" -Raw).TrimEnd()
$actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
if ($expected -cne "$actual  $filename") { throw 'Release ZIP checksum is invalid.' }
$programFiles = [Environment]::GetFolderPath([Environment+SpecialFolder]::ProgramFiles)
$installRoot = Join-Path $programFiles 'SourceLab Runner'
if (Test-Path -LiteralPath $installRoot) {
    throw 'This package test requires a disposable machine without an existing installation.'
}

$test = Join-Path ([IO.Path]::GetTempPath()) ('sourcelab-install-test-' + [Guid]::NewGuid().ToString('N'))
$expanded = Join-Path $test 'valid package'
$corrupt = Join-Path $test 'corrupt package'
$ownedInstall = $false
try {
    Expand-Archive -LiteralPath $archive -DestinationPath $expanded
    Expand-Archive -LiteralPath $archive -DestinationPath $corrupt
    [IO.File]::AppendAllText((Join-Path $corrupt 'bin/sourcelab-runner.exe'), 'verify rejection')
    $failed = $false
    try {
        & (Join-Path $corrupt 'Install.ps1')
    } catch {
        if ($_.Exception.Message -notlike 'Checksum mismatch: bin/sourcelab-runner.exe') { throw }
        $failed = $true
    }
    if (-not $failed -or (Test-Path -LiteralPath $installRoot)) {
        throw 'A corrupt package did not fail before installation.'
    }

    $ownedInstall = $true
    $install = & (Join-Path $expanded 'Install.ps1')
    $second = & (Join-Path $expanded 'Install.ps1')
    $version = (Get-Content -LiteralPath (Join-Path $expanded 'VERSION') -Raw).Trim()
    if ($install -cne (Join-Path $installRoot $version) -or $install -cne $second) {
        throw 'Reinstall did not preserve the same validated version directory.'
    }
    $write = ([Security.AccessControl.FileSystemRights]::WriteData -bor
        [Security.AccessControl.FileSystemRights]::AppendData -bor
        [Security.AccessControl.FileSystemRights]::Delete -bor
        [Security.AccessControl.FileSystemRights]::ChangePermissions -bor
        [Security.AccessControl.FileSystemRights]::TakeOwnership)
    foreach ($filename in @('sourcelab-runner.exe', 'lore.exe')) {
        $src = Join-Path $expanded "bin/$filename"
        $installed = Join-Path $install "bin/$filename"
        if ((Get-FileHash -LiteralPath $src).Hash -cne (Get-FileHash -LiteralPath $installed).Hash) {
            throw "Installed executable has unexpected bytes: $filename"
        }
        $acl = Get-Acl -LiteralPath $installed
        foreach ($access in $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
            $isPrivileged = $access.IdentityReference.Value -in @('S-1-5-18', 'S-1-5-32-544')
            if (-not $isPrivileged -and $access.AccessControlType -eq 'Allow' -and ($access.FileSystemRights -band $write)) {
                throw "Unprivileged principal can change installed executable $filename."
            }
        }
    }
    $reported = & (Join-Path $install 'bin/sourcelab-runner.exe') --version
    if ($LASTEXITCODE -ne 0 -or $reported -isnot [string] -or $reported -cne "sourcelab-runner $version") {
        throw 'Installed Runner did not report the exact Windows package version.'
    }
    & (Join-Path $install 'bin/sourcelab-runner.exe') -h
    if ($LASTEXITCODE -ne 0) { throw 'Installed runner does not start.' }
    & (Join-Path $install 'bin/lore.exe') --version
    if ($LASTEXITCODE -ne 0) { throw 'Installed official Lore does not start.' }
    & (Join-Path $PSScriptRoot 'test-windows-installed-lore.ps1') -Install $install -TempRoot $test -ExpandedPackage $expanded
    Write-Host 'Verified package checksum, rejected corrupted file, repeat install, installed executable ACLs and native binary startup.'
} finally {
    if (Test-Path -LiteralPath $test) { Remove-Item -LiteralPath $test -Recurse -Force }
    if ($ownedInstall -and (Test-Path -LiteralPath $installRoot)) {
        Remove-Item -LiteralPath $installRoot -Recurse -Force
    }
}
