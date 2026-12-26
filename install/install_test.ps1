$ErrorActionPreference = 'Stop'
$work = Join-Path ([IO.Path]::GetTempPath()) ('tether-install-test-' + [Guid]::NewGuid().ToString('N'))
$bundle = Join-Path $work 'bundle'
$bin = Join-Path $work 'bin'
$installer = Join-Path $PSScriptRoot 'install.ps1'
$saved = @{}
foreach ($name in @('TETHER_BUNDLE_DIR', 'TETHER_BIN_DIR', 'TETHER_NO_SETUP', 'TETHER_REPLACE', 'TETHER_BASE', 'TETHER_RELEASE_URL')) {
    $saved[$name] = [Environment]::GetEnvironmentVariable($name)
    [Environment]::SetEnvironmentVariable($name, $null)
}
function Assert-True([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
    Write-Output "ok $Message"
}
function Expect-Failure([string]$Pattern) {
    $failure = $null
    try { & $installer | Out-Null } catch { $failure = $_.Exception.Message }
    Assert-True ($null -ne $failure -and $failure -match $Pattern) "rejects $Pattern"
}
try {
    New-Item -ItemType Directory -Force (Join-Path $bundle 'releases') | Out-Null
    $source = Join-Path $bundle 'releases\tether-windows-amd64.exe'
    [IO.File]::WriteAllText($source, 'synthetic executable fixture')
    $entry = @{name='tether-windows-amd64.exe'; size=(Get-Item $source).Length; sha256=(Get-FileHash $source -Algorithm SHA256).Hash.ToLowerInvariant()}
    $manifest = @{schema=1; product='tether'; version='fixture'; serial=1; files=@{'windows-amd64'=$entry}}
    $manifestPath = Join-Path $bundle 'releases\manifest.json'
    $manifest | ConvertTo-Json -Depth 4 -Compress | Set-Content $manifestPath
    $env:TETHER_BUNDLE_DIR = $bundle
    $env:TETHER_BIN_DIR = $bin
    $env:TETHER_NO_SETUP = '1'
    & $installer | Out-Null
    $target = Join-Path $bin 'tether.exe'
    Assert-True ((Get-FileHash $target).Hash -eq (Get-FileHash $source).Hash) 'offline install'
    & $installer | Out-Null
    Assert-True (@(Get-ChildItem $bin -Force).Count -eq 1) 'same-version install is idempotent'
    [IO.File]::WriteAllText($target, 'previous version')
    Expect-Failure 'another version'
    Assert-True ((Get-Content $target -Raw) -eq 'previous version') 'old version retained'
    $env:TETHER_REPLACE = '1'
    & $installer | Out-Null
    Assert-True ((Get-FileHash $target).Hash -eq (Get-FileHash $source).Hash) 'explicit replacement'
    Assert-True (@(Get-ChildItem $bin -Filter '*.previous-*').Count -eq 1) 'replacement backup retained'
    $entry.size += 1
    $manifest | ConvertTo-Json -Depth 4 -Compress | Set-Content $manifestPath
    Expect-Failure 'size does not match'
    $entry.size -= 1
    $entry.sha256 = '0' * 64
    $manifest | ConvertTo-Json -Depth 4 -Compress | Set-Content $manifestPath
    Expect-Failure 'sha256 does not match'
    Assert-True ((Get-FileHash $target).Hash -eq (Get-FileHash $source).Hash) 'failed verification preserves target'
    Assert-True (@(Get-ChildItem $bin -Filter '.tether-download-*' -Force).Count -eq 0) 'temporary downloads cleaned'
    $env:TETHER_BIN_DIR = 'relative'
    Expect-Failure 'absolute path'
    $env:TETHER_BIN_DIR = $bin
    $env:TETHER_RELEASE_URL = 'http://example.invalid'
    Expect-Failure 'HTTPS'
    Write-Output 'all passed'
} finally {
    foreach ($name in $saved.Keys) { [Environment]::SetEnvironmentVariable($name, $saved[$name]) }
    if (Test-Path $work) { Remove-Item -LiteralPath $work -Recurse -Force }
}
