# flybase installer for Windows (PowerShell).
#
#   irm https://<control-plane-host>/install.ps1 | iex
#
# Downloads the flybase CLI matching your architecture from GitHub Releases,
# verifies its SHA-256, installs it under %LOCALAPPDATA%\flybase\bin, and adds
# that directory to your user PATH.
#
# Env overrides:
#   $env:FLYBASE_VERSION      tag to install (default: latest release)
#   $env:FLYBASE_INSTALL_DIR  install directory (default: %LOCALAPPDATA%\flybase\bin)
#   $env:FLYBASE_REPO         GitHub owner/repo (default: JayJamieson/flybase)
$ErrorActionPreference = 'Stop'

$repo = if ($env:FLYBASE_REPO) { $env:FLYBASE_REPO } else { 'JayJamieson/flybase' }
$bin  = 'flybase'

function Info($m) { Write-Host "==> $m" -ForegroundColor Cyan }

# Detect architecture.
$arch = if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq 'Arm64') { 'arm64' } else { 'amd64' }
$asset = "$bin-windows-$arch.exe"

# Resolve version.
$version = $env:FLYBASE_VERSION
if (-not $version) {
  Info "Resolving latest release of $repo"
  $rel = Invoke-RestMethod "https://api.github.com/repos/$repo/releases/latest"
  $version = $rel.tag_name
}
if (-not $version) { throw "could not determine the latest version; set FLYBASE_VERSION" }

$base = "https://github.com/$repo/releases/download/$version"
$tmp  = New-Item -ItemType Directory -Path (Join-Path $env:TEMP ([System.Guid]::NewGuid())) -Force
$exe  = Join-Path $tmp "$bin.exe"

Info "Downloading $asset ($version)"
Invoke-WebRequest "$base/$asset" -OutFile $exe

# Verify checksum when the release publishes checksums.txt.
try {
  $sums = (Invoke-WebRequest "$base/checksums.txt" -UseBasicParsing).Content
  $line = $sums -split "`n" | Where-Object { $_ -match "\s$([regex]::Escape($asset))\s*$" } | Select-Object -First 1
  if ($line) {
    $want = ($line -split '\s+')[0]
    $got  = (Get-FileHash $exe -Algorithm SHA256).Hash.ToLower()
    if ($want.ToLower() -ne $got) { throw "checksum mismatch for $asset (expected $want, got $got)" }
    Info "Checksum verified"
  }
} catch {
  if ($_.Exception.Message -like '*checksum mismatch*') { throw }
  Info "No checksums.txt in release; skipping verification"
}

# Install.
$dir = if ($env:FLYBASE_INSTALL_DIR) { $env:FLYBASE_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'flybase\bin' }
New-Item -ItemType Directory -Path $dir -Force | Out-Null
Move-Item -Force $exe (Join-Path $dir "$bin.exe")
Remove-Item -Recurse -Force $tmp

# Add to the user PATH if missing.
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if ($userPath -notlike "*$dir*") {
  [Environment]::SetEnvironmentVariable('Path', "$userPath;$dir", 'User')
  Info "Added $dir to your user PATH (restart your terminal to pick it up)"
}

Info "Installed $bin $version to $dir\$bin.exe"
& (Join-Path $dir "$bin.exe") version
