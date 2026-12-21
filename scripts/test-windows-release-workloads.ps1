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
    # Use SourceLab's approved host CLI/server independently from the installed
    # Runner ZIP, whose bundled CLI keeps its separately tested version.
    $hostVersion = (Get-Content -LiteralPath (Join-Path $proof 'config/lore.version') -Raw).Trim()
    if ($hostVersion -cne '0.16.0') { throw 'Update reviewed Windows host archive hashes for this SourceLab fixture.' }
    $hostTools = Join-Path $root 'source-lore'
    $null = New-Item -ItemType Directory -Path $hostTools
    function Install-VerifiedHostTool([string]$Tool, [string]$ExpectedSHA) {
        $asset = "$Tool-v$hostVersion-x86_64-pc-windows-msvc.zip"
        $zip = Join-Path $root $asset
        $extract = Join-Path $root "extract-$Tool"
        Invoke-WebRequest -Uri "https://github.com/EpicGames/lore/releases/download/v$hostVersion/$asset" -OutFile $zip -TimeoutSec 120
        if ((Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash -ine $ExpectedSHA) { throw "Official Windows $Tool digest did not match." }
        Expand-Archive -LiteralPath $zip -DestinationPath $extract
        $found = @(Get-ChildItem -LiteralPath $extract -Recurse -File -Filter "$Tool.exe")
        if ($found.Count -ne 1) { throw "Expected one official $Tool executable." }
        Copy-Item -LiteralPath $found[0].FullName -Destination (Join-Path $hostTools "$Tool.exe")
    }
    Install-VerifiedHostTool lore 'ec89e5a9112924f9c0c0add8b68f7121b6d093e6fbe30d778b8ab145b7664324'
    Install-VerifiedHostTool loreserver '6ab4957f13da874688d4355e9e54c1fb56a4ee67798a4accd55d115a9006720e'
    $test = Join-Path $root 'sourcelab-windows-integration.test.exe'
    Push-Location -LiteralPath $proof
    try {
        go test -c -o $test ./cmd/sourcelab
        & (Join-Path $PSScriptRoot 'test-windows-workload-identity.ps1') -TestBinary $test `
            -InstalledRunner (Join-Path $installed 'bin/sourcelab-runner.exe') `
            -Lore (Join-Path $installed 'bin/lore.exe') -LoreServer (Join-Path $hostTools 'loreserver.exe')
    } finally {
        Pop-Location
    }
} finally {
    Remove-Item -LiteralPath $root -Recurse -Force
}
