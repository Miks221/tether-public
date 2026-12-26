$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
if ($args -contains '--help') {
    Write-Output 'Tether: .\install.ps1 node --relay https://relay.example.com'
    Write-Output 'Copy only: $env:TETHER_NO_SETUP="1"; .\install.ps1'
    return
}
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT -or -not [Environment]::Is64BitOperatingSystem) {
    throw 'tether install: 64-bit Windows is required'
}
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
$base = 'https://github.com/Miks221/tether-public/releases/latest/download'
if ($env:TETHER_RELEASE_URL) { $base = $env:TETHER_RELEASE_URL.TrimEnd('/') }
if ($env:TETHER_BASE) { $base = $env:TETHER_BASE.TrimEnd('/') + '/releases' }
if ($base -notmatch '^https://') { throw 'tether install: download source must use HTTPS' }
$bundle = $env:TETHER_BUNDLE_DIR
if (-not $bundle -and $PSScriptRoot -and (Test-Path -LiteralPath (Join-Path $PSScriptRoot 'releases'))) { $bundle = $PSScriptRoot }
$dir = if ($env:TETHER_BIN_DIR) { $env:TETHER_BIN_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\tether' }
foreach ($directory in @($dir, $bundle)) {
    if ($directory -and $directory -notmatch '^(?:[A-Za-z]:[\\/]|\\\\[^\\/]+[\\/][^\\/]+[\\/])') {
        throw 'tether install: directory must be an absolute path'
    }
}
$platform = 'windows-amd64'
if ($bundle) {
    $manifest = Get-Content -Raw -LiteralPath (Join-Path $bundle 'releases\manifest.json') | ConvertFrom-Json
} else {
    $manifest = Invoke-RestMethod -UseBasicParsing -Uri "$base/manifest.json" -Headers @{ 'Cache-Control' = 'no-cache' }
}
$file = $manifest.files.$platform
if (-not $file -or $file.name -ne "tether-$platform.exe" -or $file.sha256 -cnotmatch '^[0-9a-f]{64}$' -or [long]$file.size -le 0) {
    throw "tether install: the release manifest has no valid $platform build"
}
$exe = Join-Path $dir 'tether.exe'
if (Test-Path -LiteralPath $exe) {
    $existing = Get-Item -Force -LiteralPath $exe
    if ($existing.PSIsContainer -or ($existing.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'tether install: the target must be a regular file, not a link'
    }
}
New-Item -ItemType Directory -Force -Path $dir | Out-Null
$tmp = Join-Path $dir ('.tether-download-' + [Guid]::NewGuid().ToString('N'))
$backup = $null
try {
    if ($bundle) {
        Copy-Item -LiteralPath (Join-Path $bundle ('releases\' + $file.name)) -Destination $tmp
    } else {
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$($file.name)" -OutFile $tmp
    }
    if ((Get-Item -LiteralPath $tmp).Length -ne [long]$file.size) { throw 'tether install: size does not match the manifest' }
    $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $tmp).Hash.ToLowerInvariant()
    if ($got -ne $file.sha256) { throw 'tether install: sha256 does not match the manifest' }
    $same = $false
    if (Test-Path -LiteralPath $exe) {
        $same = (Get-FileHash -Algorithm SHA256 -LiteralPath $exe).Hash.ToLowerInvariant() -eq $got
        if (-not $same) {
            if ($env:TETHER_REPLACE -ne '1') { throw 'tether install: another version is installed; use tether update or set TETHER_REPLACE=1' }
            $backup = $exe + '.previous-' + [Guid]::NewGuid().ToString('N')
            Move-Item -LiteralPath $exe -Destination $backup
        }
    }
    if (-not $same) {
        try { Move-Item -LiteralPath $tmp -Destination $exe } catch {
            if ($backup -and -not (Test-Path -LiteralPath $exe)) { Move-Item -LiteralPath $backup -Destination $exe }
            throw
        }
    }
} finally {
    if (Test-Path -LiteralPath $tmp) { Remove-Item -Force -LiteralPath $tmp }
}
Write-Output "installed $exe"
if ($backup) { Write-Output "previous version retained at $backup" }
if ($env:TETHER_NO_SETUP -eq '1') { return }
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not $userPath) { $userPath = '' }
if (-not (($userPath -split ';') -contains $dir)) {
    [Environment]::SetEnvironmentVariable('Path', (($userPath.TrimEnd(';') + ';' + $dir).TrimStart(';')), 'User')
}
if (-not (($env:Path -split ';') -contains $dir)) { $env:Path = "$env:Path;$dir" }
& $exe setup @args
if ($LASTEXITCODE -ne 0) { throw "tether setup failed with exit code $LASTEXITCODE" }
