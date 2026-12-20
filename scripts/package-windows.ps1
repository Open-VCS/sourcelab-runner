# Run on x64 Windows with Go and PowerShell. Writes a versioned payload in a
# stable-name archive; the release tag provides the version in the download URL.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $Version,
    [Parameter(Mandatory)][string] $OutputDirectory
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

if ($Version -cnotmatch '\A(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?\z' -or $Version.Length -gt 125) {
    throw 'Supply the release version without v (for example 0.1.0 or 0.1.0-rc.1).'
}
if ($env:OS -ne 'Windows_NT' -or $env:PROCESSOR_ARCHITECTURE -ne 'AMD64') {
    throw 'The Windows AMD64 package must be built and checked on x64 Windows.'
}
Add-Type -AssemblyName System.IO.Compression
Add-Type -AssemblyName System.IO.Compression.FileSystem
$root = Split-Path -Parent $PSScriptRoot
$versionSource = (Get-Content -LiteralPath (Join-Path $root 'internal/runner/lore.version') -Raw).Trim()
if ($versionSource -cne '0.15.0') {
    throw 'Update the reviewed official Windows Lore archive checksum before packaging this version.'
}
$expected = 'c5cf10c6927a88aa39bb61c7cf280dc0daf30549d60bc46dc4e8305bc71a9442'
$utf8 = New-Object System.Text.UTF8Encoding($false)
$out = [IO.Path]::GetFullPath($OutputDirectory)
$archiveName = 'sourcelab-runner-windows-amd64.zip'
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('sourcelab-package-' + [Guid]::NewGuid().ToString('N'))
$stage = Join-Path $tmp 'stage'
$null = New-Item -ItemType Directory -Path $tmp,$stage,(Join-Path $stage 'bin'),(Join-Path $stage 'licenses/lore')
try {
    $download = Join-Path $tmp 'lore.zip'
    $asset = "lore-v$versionSource-x86_64-pc-windows-msvc.zip"
    Invoke-WebRequest -UseBasicParsing -Uri "https://github.com/EpicGames/lore/releases/download/v$versionSource/$asset" -OutFile $download -TimeoutSec 120
    if ((Get-FileHash -LiteralPath $download -Algorithm SHA256).Hash -ine $expected) {
        throw 'Pinned official Lore archive checksum mismatch.'
    }
    $inputZip = [IO.Compression.ZipFile]::OpenRead($download)
    try {
        $upstream = @{
            'lore.exe' = 'bin/lore.exe'
            'LICENSE.txt' = 'licenses/lore/LICENSE.txt'
            'THIRD-PARTY-NOTICES.txt' = 'licenses/lore/THIRD-PARTY-NOTICES.txt'
        }
        foreach ($name in $upstream.Keys) {
            $entry = $inputZip.GetEntry($name)
            if ($null -eq $entry) { throw "Official Lore archive is missing $name." }
            [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, (Join-Path $stage $upstream[$name]), $false)
        }
    } finally {
        $inputZip.Dispose()
    }
    $reported = & (Join-Path $stage 'bin/lore.exe') --version
    if ($LASTEXITCODE -ne 0 -or $reported -cnotmatch ('\Alore ' + [regex]::Escape($versionSource) + '(?:\+[0-9]+)?\z')) {
        throw 'Bundled official Lore did not report the pinned version.'
    }

    $runner = Join-Path $stage 'bin/sourcelab-runner.exe'
    $go = Get-Command go -CommandType Application -ErrorAction Stop | Select-Object -First 1
    $previousGOOS, $previousGOARCH, $previousCGO = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
    Push-Location -LiteralPath $root
    try {
        $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = 'windows', 'amd64', '0'
        # Bind automatic sibling selection to the bytes extracted from the
        # checksum-pinned upstream archive, not just the executable's name.
        $loreDigest = (Get-FileHash -LiteralPath (Join-Path $stage 'bin/lore.exe') -Algorithm SHA256).Hash.ToLowerInvariant()
        $flags = "-X main.buildVersion=$Version -X github.com/Open-VCS/sourcelab-runner/internal/runner.windowsBundleDigest=$loreDigest"
        & $go.Source build -mod=readonly -buildvcs=false -trimpath -ldflags $flags -o $runner ./cmd/sourcelab-runner
        if ($LASTEXITCODE -ne 0) { throw 'Failed to build a native Windows runner.' }
    } finally {
        $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $previousGOOS, $previousGOARCH, $previousCGO
        Pop-Location
    }
    # A Go cross-compile alone cannot prove Windows execution. Run exact bytes
    # that go into the archive here; CI must separately run an installed job.
    & $runner -h
    if ($LASTEXITCODE -ne 0) { throw 'Packaged runner could not execute on Windows.' }

    Copy-Item -LiteralPath (Join-Path $root 'LICENSE') -Destination (Join-Path $stage 'LICENSE')
    Copy-Item -LiteralPath (Join-Path $root 'packaging/install-windows.ps1') -Destination (Join-Path $stage 'Install.ps1')
    [IO.File]::WriteAllText((Join-Path $stage 'VERSION'), "$Version`n", $utf8)
    [string[]] $paths = @(
        'bin/lore.exe', 'bin/sourcelab-runner.exe', 'Install.ps1', 'LICENSE',
        'licenses/lore/LICENSE.txt', 'licenses/lore/THIRD-PARTY-NOTICES.txt', 'VERSION'
    )
    [Array]::Sort($paths, [StringComparer]::Ordinal)
    $hashes = foreach ($name in $paths) {
        $hash = (Get-FileHash -LiteralPath (Join-Path $stage $name) -Algorithm SHA256).Hash.ToLowerInvariant()
        "$hash  $name"
    }
    [IO.File]::WriteAllText((Join-Path $stage 'SHA256SUMS'), ($hashes -join "`n") + "`n", $utf8)
    $fixed = [DateTimeOffset]::new(2000, 1, 1, 0, 0, 0, [TimeSpan]::Zero)
    $file = Join-Path $tmp $archiveName
    $zip = [IO.Compression.ZipFile]::Open($file, [IO.Compression.ZipArchiveMode]::Create)
    try {
        foreach ($name in ($paths + 'SHA256SUMS')) {
            $entry = $zip.CreateEntry($name, [IO.Compression.CompressionLevel]::Optimal)
            # Assign deterministic metadata before writing the entry stream.
            $entry.LastWriteTime = $fixed
            $entry.ExternalAttributes = 0
            $inputFile = [IO.File]::OpenRead((Join-Path $stage $name))
            try {
                $destination = $entry.Open()
                try { $inputFile.CopyTo($destination) }
                finally { $destination.Dispose() }
            } finally {
                $inputFile.Dispose()
            }
        }
    } finally {
        $zip.Dispose()
    }
    $sha = (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash.ToLowerInvariant()
    [IO.File]::WriteAllText("$file.sha256", "$sha  $archiveName`n", $utf8)
    $null = New-Item -ItemType Directory -Path $out -Force
    Copy-Item -LiteralPath $file,"$file.sha256" -Destination $out
} finally {
    Remove-Item -LiteralPath $tmp -Force -Recurse
}
