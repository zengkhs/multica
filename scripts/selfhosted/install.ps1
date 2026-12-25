# Multica CLI installer for the self-hosted downloads mirror (Windows).
#
#   irm http://192.168.28.177:30890/downloads/install.ps1 | iex
#
# Reads `manifest.json` next to this script and installs the Windows CLI build
# it points at. Override the mirror with $env:MULTICA_DOWNLOAD_BASE_URL.
$ErrorActionPreference = "Stop"

$BaseUrl = if ($env:MULTICA_DOWNLOAD_BASE_URL) { $env:MULTICA_DOWNLOAD_BASE_URL.TrimEnd("/") } else { "http://192.168.28.177:30890/downloads" }

function Write-Info { param([string]$Message) Write-Host "==> $Message" -ForegroundColor Cyan }
function Write-Ok   { param([string]$Message) Write-Host "[ok] $Message" -ForegroundColor Green }
function Write-Fail { param([string]$Message) Write-Host "[x] $Message" -ForegroundColor Red; exit 1 }

function Get-CliArch {
    $arch = $env:PROCESSOR_ARCHITECTURE
    if ($env:PROCESSOR_ARCHITEW6432) { $arch = $env:PROCESSOR_ARCHITEW6432 }
    switch ($arch) {
        "AMD64" { return "amd64" }
        "ARM64" { return "arm64" }
        default { Write-Fail "Unsupported architecture: $arch" }
    }
}

function Add-ToUserPath {
    param([string]$Dir)
    $currentPath = [Environment]::GetEnvironmentVariable("Path", "User")
    if ($currentPath -and ($currentPath.Split(";") -contains $Dir)) { return }
    $newPath = if ($currentPath) { "$currentPath;$Dir" } else { $Dir }
    [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
    if ($env:Path -notlike "*$Dir*") { $env:Path = "$Dir;$env:Path" }
    Write-Info "Added $Dir to user PATH (restart your terminal for other sessions to pick it up)."
}

$platform = "windows-$(Get-CliArch)"
$manifestUrl = "$BaseUrl/manifest.json"
Write-Info "Reading $manifestUrl ..."
try {
    $manifest = Invoke-RestMethod -Uri $manifestUrl -ErrorAction Stop
} catch {
    Write-Fail "Could not download ${manifestUrl}: $_"
}

$cli = $manifest.cli
$latest = if ($cli) { $cli.latest } else { $null }
$artifact = $null
if ($cli -and $latest -and $cli.artifacts -and $cli.artifacts.$latest) {
    $artifact = $cli.artifacts.$latest.$platform
}
if (-not $artifact -or -not $artifact.url) {
    Write-Fail "No Multica CLI build published for $platform yet. Check $manifestUrl for available builds."
}

$url = if ($artifact.url -match "^https?://") { $artifact.url } else { "$BaseUrl/$($artifact.url.TrimStart('/'))" }
$tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) "multica-install"
if (Test-Path $tmpDir) { Remove-Item $tmpDir -Recurse -Force }
New-Item -ItemType Directory -Path $tmpDir | Out-Null

$archive = Join-Path $tmpDir ([System.IO.Path]::GetFileName(($url -split "\?")[0]))
Write-Info "Downloading $url ..."
try {
    Invoke-WebRequest -Uri $url -OutFile $archive -UseBasicParsing
} catch {
    Remove-Item $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
    Write-Fail "Failed to download CLI binary: $_"
}

if ($artifact.sha256) {
    $actual = (Get-FileHash -Path $archive -Algorithm SHA256).Hash.ToLower()
    if ($actual -ne $artifact.sha256.ToLower()) {
        Remove-Item $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
        Write-Fail "Checksum verification failed. Expected: $($artifact.sha256), Got: $actual"
    }
    Write-Ok "Checksum verified"
}

$extractDir = Join-Path $tmpDir "extracted"
Expand-Archive -Path $archive -DestinationPath $extractDir -Force

$binName = if ($artifact.entry) { $artifact.entry } else { "multica.exe" }
$binSrc = Join-Path $extractDir $binName
if (-not (Test-Path $binSrc)) {
    $found = Get-ChildItem -Path $extractDir -Filter $binName -Recurse | Select-Object -First 1
    if ($found) { $binSrc = $found.FullName }
}
if (-not (Test-Path $binSrc)) {
    Remove-Item $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
    Write-Fail "$binName not found in downloaded archive."
}

$binDir = Join-Path $env:USERPROFILE ".multica\bin"
if (-not (Test-Path $binDir)) { New-Item -ItemType Directory -Path $binDir -Force | Out-Null }
Copy-Item $binSrc (Join-Path $binDir $binName) -Force
Remove-Item $tmpDir -Recurse -Force -ErrorAction SilentlyContinue

Add-ToUserPath $binDir
Write-Ok "Multica CLI $latest installed to $binDir\$binName"
try {
    & (Join-Path $binDir $binName) version
} catch {
}
