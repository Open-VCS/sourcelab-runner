# Installs verified binaries side by side. Does not create, modify or start a
# Windows service, write credentials, or replace a running version.
[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

if ($env:OS -ne 'Windows_NT' -or $env:PROCESSOR_ARCHITECTURE -ne 'AMD64') {
    throw 'Use 64-bit PowerShell on x64 Windows.'
}
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = [Security.Principal.WindowsPrincipal]::new($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Run Install.ps1 from an elevated PowerShell. Start the runner separately as a dedicated non-admin account.'
}

$paths = @(
    'bin/lore.exe', 'bin/sourcelab-runner.exe', 'Install.ps1', 'LICENSE',
    'licenses/lore/LICENSE.txt', 'licenses/lore/THIRD-PARTY-NOTICES.txt', 'VERSION'
)
$hashes = [Collections.Generic.Dictionary[string,string]]::new([StringComparer]::Ordinal)
foreach ($line in (Get-Content -LiteralPath (Join-Path $PSScriptRoot 'SHA256SUMS'))) {
    if ($line -cnotmatch '\A([a-f0-9]{64})  ([A-Za-z0-9./-]+)\z' -or $Matches[2] -cnotin $paths) {
        throw 'Invalid release checksum manifest.'
    }
    $hashes.Add($Matches[2], $Matches[1])
}
if ($hashes.Count -ne $paths.Count) { throw 'Incomplete release checksum manifest.' }

function Test-Payload([string] $Directory) {
    foreach ($child in @('bin', 'licenses', 'licenses/lore')) {
        $dir = Get-Item -LiteralPath (Join-Path $Directory $child) -Force
        if (-not $dir.PSIsContainer -or ($dir.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw "Unsafe payload directory: $child"
        }
    }
    foreach ($name in $paths) {
        $file = Join-Path $Directory $name
        $item = Get-Item -LiteralPath $file -Force
        if ($item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw "Unsafe payload entry: $name"
        }
        if ((Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ine $hashes[$name]) {
            throw "Checksum mismatch: $name"
        }
    }
}

function Set-InstallDirectoryAcl([string] $Directory) {
    $acl = Get-Acl -LiteralPath $Directory
    $acl.SetAccessRuleProtection($true, $false)
    foreach ($rule in @($acl.Access)) { $acl.RemoveAccessRuleAll($rule) }
    $admin = [Security.Principal.SecurityIdentifier]::new('S-1-5-32-544')
    $system = [Security.Principal.SecurityIdentifier]::new('S-1-5-18')
    $users = [Security.Principal.SecurityIdentifier]::new('S-1-5-32-545')
    $acl.SetOwner($admin)
    foreach ($account in @($admin, $system, $users)) {
        $rights = if ($account -eq $users) { 'ReadAndExecute' } else { 'FullControl' }
        $rule = [Security.AccessControl.FileSystemAccessRule]::new(
            $account, $rights, 'ContainerInherit,ObjectInherit', 'None', 'Allow')
        $acl.AddAccessRule($rule)
    }
    Set-Acl -LiteralPath $Directory -AclObject $acl
}

function Assert-ProtectedInstallRoot([string] $Directory) {
    $acl = Get-Acl -LiteralPath $Directory
    $admin = 'S-1-5-32-544'
    $system = 'S-1-5-18'
    if (-not $acl.AreAccessRulesProtected -or $acl.GetOwner([Security.Principal.SecurityIdentifier]).Value -notin @($admin, $system)) {
        throw 'Existing installation root has unexpected ownership or inherited permissions; refusing to change it.'
    }
    $write = ([Security.AccessControl.FileSystemRights]::WriteData -bor
        [Security.AccessControl.FileSystemRights]::AppendData -bor
        [Security.AccessControl.FileSystemRights]::WriteAttributes -bor
        [Security.AccessControl.FileSystemRights]::WriteExtendedAttributes -bor
        [Security.AccessControl.FileSystemRights]::DeleteSubdirectoriesAndFiles -bor
        [Security.AccessControl.FileSystemRights]::Delete -bor
        [Security.AccessControl.FileSystemRights]::ChangePermissions -bor
        [Security.AccessControl.FileSystemRights]::TakeOwnership)
    foreach ($access in $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
        if ($access.IdentityReference.Value -notin @($admin, $system) -and
            $access.AccessControlType -eq 'Allow' -and ($access.FileSystemRights -band $write)) {
            throw 'Existing installation root is writable by an unexpected principal; refusing to change it.'
        }
    }
}

Test-Payload $PSScriptRoot
$version = (Get-Content -LiteralPath (Join-Path $PSScriptRoot 'VERSION') -Raw).Trim()
if ($version -cnotmatch '\A(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?\z' -or $version.Length -gt 125) {
    throw 'Invalid packaged version.'
}
$programFiles = [Environment]::GetFolderPath([Environment+SpecialFolder]::ProgramFiles)
if ([string]::IsNullOrWhiteSpace($programFiles)) { throw 'Program Files is unavailable.' }
$base = Join-Path $programFiles 'SourceLab Runner'
$newRoot = -not (Test-Path -LiteralPath $base)
if ($newRoot) { $null = New-Item -ItemType Directory -Path $base }
$baseItem = Get-Item -LiteralPath $base -Force
if (-not $baseItem.PSIsContainer -or ($baseItem.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
    throw 'The installation root is not a regular directory.'
}
if ($newRoot) { Set-InstallDirectoryAcl $base }
Assert-ProtectedInstallRoot $base
$target = Join-Path $base $version
if (Test-Path -LiteralPath $target) {
    $targetItem = Get-Item -LiteralPath $target -Force
    if (-not $targetItem.PSIsContainer -or ($targetItem.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'The version installation path is not a regular directory.'
    }
    Test-Payload $target
    Write-Output $target
    return
}
$staged = Join-Path $base ('.install-' + [Guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $staged
try {
    foreach ($name in $paths) {
        $new = Join-Path $staged $name
        $null = New-Item -ItemType Directory -Path (Split-Path -Parent $new) -Force
        Copy-Item -LiteralPath (Join-Path $PSScriptRoot $name) -Destination $new
    }
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'SHA256SUMS') -Destination $staged
    Test-Payload $staged
    [IO.Directory]::Move($staged, $target)
    Write-Output $target
} finally {
    if (Test-Path -LiteralPath $staged) { Remove-Item -LiteralPath $staged -Recurse -Force }
}
