# Install git-crux from the latest GitHub release into
# $env:LOCALAPPDATA\git-crux (override with $env:PREFIX). Windows amd64 only.
#
#   irm https://raw.githubusercontent.com/jonhadfield/git-crux/main/install.ps1 | iex
#
# Or from a release asset:
#   irm https://github.com/jonhadfield/git-crux/releases/latest/download/install.ps1 | iex
#
# Optional env:
#   PREFIX            install directory (default: $env:LOCALAPPDATA\git-crux)
#   GIT_CRUX_VERSION  tag to install, with or without leading v (default: latest)
#   GIT_CRUX_REPO     owner/name (default jonhadfield/git-crux)

$ErrorActionPreference = 'Stop'

$Repo = if ($env:GIT_CRUX_REPO) { $env:GIT_CRUX_REPO } else { 'jonhadfield/git-crux' }
$Prefix = if ($env:PREFIX) { $env:PREFIX } else { Join-Path $env:LOCALAPPDATA 'git-crux' }
$Base = "https://github.com/$Repo/releases"

if (-not [Environment]::Is64BitOperatingSystem) {
	throw "git-crux install: Windows amd64 only"
}

if ($env:GIT_CRUX_VERSION) {
	$tag = $env:GIT_CRUX_VERSION.TrimStart('v')
	$tag = "v$tag"
	$assetBase = "$Base/download/$tag"
} else {
	$tag = 'latest'
	$assetBase = "$Base/latest/download"
}

$archive = 'git-crux_windows_amd64.zip'
$tmpdir = Join-Path ([System.IO.Path]::GetTempPath()) ("git-crux-install-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmpdir | Out-Null
try {
	Write-Host "git-crux install: downloading $archive ($tag)"
	$archivePath = Join-Path $tmpdir $archive
	$checksumsPath = Join-Path $tmpdir 'checksums.txt'
	Invoke-WebRequest -Uri "$assetBase/$archive" -OutFile $archivePath -UseBasicParsing
	Invoke-WebRequest -Uri "$assetBase/checksums.txt" -OutFile $checksumsPath -UseBasicParsing

	$expected = $null
	foreach ($line in Get-Content $checksumsPath) {
		$parts = $line -split '\s+', 2
		if ($parts.Count -ge 2 -and $parts[1] -eq $archive) {
			$expected = $parts[0].ToLowerInvariant()
			break
		}
	}
	if (-not $expected) {
		throw "git-crux install: no checksum entry for $archive"
	}

	$got = (Get-FileHash -Algorithm SHA256 -Path $archivePath).Hash.ToLowerInvariant()
	if ($got -ne $expected) {
		throw "git-crux install: checksum mismatch for $archive`n  expected: $expected`n  got:      $got"
	}

	Expand-Archive -Force -Path $archivePath -DestinationPath $tmpdir
	$src = Join-Path $tmpdir 'git-crux.exe'
	if (-not (Test-Path $src)) {
		throw "git-crux install: archive did not contain git-crux.exe"
	}

	New-Item -ItemType Directory -Force -Path $Prefix | Out-Null
	$dest = Join-Path $Prefix 'git-crux.exe'
	Copy-Item -Force -Path $src -Destination $dest

	Write-Host "git-crux install: installed to $dest"
	try {
		& $dest version | Out-Host
	} catch {
		# Best-effort only: do not fail the install if this host cannot exec the binary.
	}

	$pathEntries = $env:PATH -split ';'
	if ($pathEntries -contains $Prefix) {
		Write-Host "git-crux install: ready — try: git crux -m `"...`""
	} else {
		Write-Host "git-crux install: add $Prefix to PATH if git-crux is not found"
	}
} finally {
	Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $tmpdir
}
