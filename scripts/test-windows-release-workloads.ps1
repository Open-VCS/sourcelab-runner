# Only run on a disposable Windows host. The same package that passes this
# test becomes the candidate release artifact; no rebuild for publication.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $BundleDirectory,
    [Parameter(Mandatory)][string] $SourceLabRevision
)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
Set-StrictMode -Version Latest
if (-not $IsWindows) { throw 'Installed Runner jobs must be tested on Windows.' }
if ($SourceLabRevision -cnotmatch '\A[0-9a-f]{40}\z') {
    throw 'Expected an exact, reviewed SourceLab fixture revision.'
}
$archiveName = 'sourcelab-runner-windows-amd64.zip'
$archive = Join-Path $BundleDirectory $archiveName
$expected = (Get-Content -LiteralPath "$archive.sha256" -Raw).TrimEnd()
$hash = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
if ($expected -cne "$hash  $archiveName") { throw 'The Runner package did not match its checksum.' }

$root = Join-Path ([IO.Path]::GetTempPath()) ('sl-release-proof-' + [Guid]::NewGuid().ToString('N'))
$proof = Join-Path $root 'SourceLab'
$null = New-Item -ItemType Directory -Path $root,$proof
try {
    git -C $proof init -q
    git -C $proof fetch -q --depth=1 https://github.com/Open-VCS/SourceLab.git $SourceLabRevision
    git -C $proof checkout --detach FETCH_HEAD
    if ((git -C $proof rev-parse HEAD) -cne $SourceLabRevision) {
        throw 'SourceLab fixture revision did not match.'
    }
    $files = Join-Path $root 'package'
    Expand-Archive -LiteralPath $archive -DestinationPath $files
    $installed = & (Join-Path $files 'Install.ps1')
    $serverArchive = Join-Path $root 'loreserver.zip'
    $serversPath = Join-Path $root 'loreserver'
    $serverURL = 'https://github.com/EpicGames/lore/releases/download/v0.15.0/loreserver-v0.15.0-x86_64-pc-windows-msvc.zip'
    $serverSHA = '2021939df2f8538ff776ae90c8204e1576ec4eca7bf873f41bf2bf9262126eb7'
    Invoke-WebRequest -Uri $serverURL -OutFile $serverArchive -TimeoutSec 120
    if ((Get-FileHash -LiteralPath $serverArchive -Algorithm SHA256).Hash -ine $serverSHA) {
        throw 'Official Windows Lore server digest did not match.'
    }
    Expand-Archive -LiteralPath $serverArchive -DestinationPath $serversPath
    $servers = @(Get-ChildItem -LiteralPath $serversPath -Recurse -File -Filter 'loreserver.exe')
    if ($servers.Count -ne 1) { throw 'Expected one verified Lore server executable.' }
    $test = Join-Path $root 'sourcelab-windows-integration.test.exe'
    Push-Location -LiteralPath $proof
    try {
        go test -c -o $test ./cmd/sourcelab
        & (Join-Path $PSScriptRoot 'test-windows-workload-identity.ps1') -TestBinary $test `
            -InstalledRunner (Join-Path $installed 'bin/sourcelab-runner.exe') `
            -Lore (Join-Path $installed 'bin/lore.exe') -LoreServer $servers[0].FullName
    } finally {
        Pop-Location
    }
} finally {
    Remove-Item -LiteralPath $root -Recurse -Force
}
