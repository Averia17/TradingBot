#requires -Version 7.0

[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [ValidatePattern('^(?:[0-9a-f]{40}|[0-9a-f]{64})$')]
    [string] $Commit,

    [Parameter(Mandatory)]
    [string] $OutputDirectory
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
if (-not $IsWindows) {
    throw 'The Phantom release packager requires Windows.'
}

function Get-PlainDirectory([string] $Path) {
    $item = Get-Item -LiteralPath $Path -Force
    if ($item -isnot [IO.DirectoryInfo]) {
        throw 'A release path must be a filesystem directory.'
    }
    for ($ancestor = $item; $null -ne $ancestor; $ancestor = $ancestor.Parent) {
        if ($ancestor.Attributes -band [IO.FileAttributes]::ReparsePoint) {
            throw 'Release paths must use physical directories.'
        }
    }
    return $item
}

function Invoke-ReleaseGo([string[]] $Arguments, [switch] $CaptureOutput) {
    $start = [Diagnostics.ProcessStartInfo]::new()
    $start.FileName = $goPath
    $start.WorkingDirectory = $modulePath
    $start.UseShellExecute = $false
    $start.RedirectStandardOutput = $CaptureOutput.IsPresent
    $start.Environment.Clear()
    foreach ($name in @('PATH', 'SystemRoot', 'SystemDrive', 'WINDIR', 'COMSPEC',
            'USERPROFILE', 'LOCALAPPDATA', 'HOME', 'GOPATH', 'GOCACHE', 'GOMODCACHE')) {
        $value = [Environment]::GetEnvironmentVariable($name, 'Process')
        if ($value) {
            $start.Environment[$name] = $value
        }
    }
    foreach ($name in @('TEMP', 'TMP', 'TMPDIR')) {
        $start.Environment[$name] = $buildTemp
    }
    $start.Environment['GOENV'] = 'off'
    $start.Environment['GOWORK'] = 'off'
    $start.Environment['GOTOOLCHAIN'] = 'local'
    $start.Environment['GOPROXY'] = 'off'
    $start.Environment['GONOPROXY'] = 'none'
    $start.Environment['GOSUMDB'] = 'off'
    $start.Environment['GOVCS'] = '*:off'
    $start.Environment['CGO_ENABLED'] = '0'
    foreach ($argument in $Arguments) {
        $start.ArgumentList.Add($argument)
    }
    $process = [Diagnostics.Process]::Start($start)
    try {
        if ($CaptureOutput) {
            $output = $process.StandardOutput.ReadToEnd()
        }
        $process.WaitForExit()
        if ($process.ExitCode -ne 0) {
            throw "Release check failed: go $($Arguments -join ' ')"
        }
        if ($CaptureOutput) {
            return $output
        }
    } finally {
        $process.Dispose()
    }
}

foreach ($name in @('GIT_DIR', 'GIT_WORK_TREE', 'GIT_INDEX_FILE', 'GIT_COMMON_DIR',
        'GIT_OBJECT_DIRECTORY', 'GIT_ALTERNATE_OBJECT_DIRECTORIES', 'GIT_NAMESPACE')) {
    if ([Environment]::GetEnvironmentVariable($name, 'Process')) {
        throw 'Unset Git repository overrides before packaging a release.'
    }
}
$checkout = Get-PlainDirectory ([IO.Path]::Combine($PSScriptRoot, '..', '..'))
$gitPath = (Get-Command git -CommandType Application | Select-Object -First 1).Source
$top = & $gitPath --no-replace-objects -C $checkout.FullName rev-parse --show-toplevel
if ($LASTEXITCODE -ne 0 -or (Get-PlainDirectory $top).FullName -cne $checkout.FullName) {
    throw 'The release script must be run from its TradingBot checkout.'
}
$head = & $gitPath --no-replace-objects -C $checkout.FullName rev-parse --verify HEAD
if ($LASTEXITCODE -ne 0 -or $head -cne $Commit) {
    throw 'Select the full commit hash of the current checkout.'
}
$dirty = @(& $gitPath --no-replace-objects -C $checkout.FullName status --porcelain=v1 --untracked-files=all --ignore-submodules=none)
if ($LASTEXITCODE -ne 0 -or $dirty.Count -ne 0) {
    throw 'Release packaging requires a clean checkout, including untracked files.'
}
$moduleFiles = @(& $gitPath --no-replace-objects -C $checkout.FullName ls-tree -r --name-only $Commit -- services/venue-quotes)
if ($LASTEXITCODE -ne 0 -or ($moduleFiles | Where-Object { $_ -match '(?:^|/)\.env(?:$|\.)' -and $_ -notmatch '/\.env\.example$' })) {
    throw 'The release source must exclude local environment files.'
}

$target = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDirectory)
$target = [IO.Path]::TrimEndingDirectorySeparator($target)
$parent = Get-PlainDirectory ([IO.Path]::GetDirectoryName($target))
$target = [IO.Path]::Combine($parent.FullName, [IO.Path]::GetFileName($target))
$relative = [IO.Path]::GetRelativePath($checkout.FullName, $target)
if (-not [IO.Path]::IsPathRooted($relative) -and $relative -ne '..' -and
    -not $relative.StartsWith('..' + [IO.Path]::DirectorySeparatorChar, [StringComparison]::Ordinal)) {
    throw 'Place the release directory outside the checkout.'
}
for ($ancestor = $parent; $null -ne $ancestor; $ancestor = $ancestor.Parent) {
    if (Test-Path -LiteralPath (Join-Path $ancestor.FullName '.git')) {
        throw 'Place the release directory outside any Git checkout.'
    }
}
if (Test-Path -LiteralPath $target) {
    throw 'Choose a new release directory.'
}
$goPath = (Get-Command go -CommandType Application | Select-Object -First 1).Source
$staging = [IO.Directory]::CreateDirectory([IO.Path]::Combine($parent.FullName, '.phantom-package-' + [Guid]::NewGuid().ToString('N')))
try {
    $archive = Join-Path $staging.FullName 'source.zip'
    & $gitPath --no-replace-objects -C $checkout.FullName archive --format=zip "--output=$archive" $Commit services/venue-quotes
    if ($LASTEXITCODE -ne 0) {
        throw 'Could not archive the selected Go module.'
    }
    $source = Join-Path $staging.FullName 'source'
    [IO.Compression.ZipFile]::ExtractToDirectory($archive, $source)
    $modulePath = Join-Path $source 'services/venue-quotes'
    if (-not (Test-Path -LiteralPath (Join-Path $modulePath 'cmd/jupiter-phantom') -PathType Container)) {
        throw 'The selected commit does not contain the Phantom command.'
    }
    $buildTemp = [IO.Directory]::CreateDirectory((Join-Path $staging.FullName 'temp')).FullName
    $candidate = [IO.Directory]::CreateDirectory((Join-Path $staging.FullName 'candidate')).FullName
    $info = Invoke-ReleaseGo -Arguments @('env', '-json', 'GOOS', 'GOARCH', 'GOVERSION') -CaptureOutput | ConvertFrom-Json
    $directive = Get-Content -LiteralPath (Join-Path $modulePath 'go.mod') |
        Select-String -Pattern '^go ([0-9]+\.[0-9]+\.[0-9]+)$'
    if (-not $directive -or $info.GOVERSION -cne ('go' + $directive.Matches[0].Groups[1].Value)) {
        throw 'Install the exact Go version pinned in the selected commit before packaging.'
    }
    if ($info.GOOS -cne 'windows') {
        throw 'The selected Go toolchain must build a Windows executable.'
    }
    $binaryName = 'jupiter-phantom.exe'
    $binary = Join-Path $candidate $binaryName
    Invoke-ReleaseGo -Arguments @('mod', 'verify')
    Invoke-ReleaseGo -Arguments @('vet', '-mod=readonly', './...')
    Invoke-ReleaseGo -Arguments @('test', '-mod=readonly', '-count=1', './...')
    Invoke-ReleaseGo -Arguments @('build', '-mod=readonly', '-trimpath', '-buildvcs=false', '-o', $binary, './cmd/jupiter-phantom')
    $manifest = [ordered]@{
        schema_version = '1.0'
        component = 'jupiter-phantom'
        source_commit = $Commit
        platform = "$($info.GOOS)/$($info.GOARCH)"
        go_version = $info.GOVERSION
        binary = [ordered]@{
            file = $binaryName
            sha256 = (Get-FileHash -LiteralPath $binary -Algorithm SHA256).Hash.ToLowerInvariant()
        }
        checks = @(
            'go mod verify',
            'go vet -mod=readonly ./...',
            'go test -mod=readonly -count=1 ./...',
            'go build -mod=readonly -trimpath -buildvcs=false ./cmd/jupiter-phantom'
        )
    }
    $manifestPath = Join-Path $candidate 'release.json'
    $manifest | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath $manifestPath -Encoding utf8NoBOM
    $manifestHash = (Get-FileHash -LiteralPath $manifestPath -Algorithm SHA256).Hash.ToLowerInvariant()
    [IO.Directory]::Move($candidate, $target)
    Write-Output "Manifest SHA-256 $manifestHash"
} finally {
    $cleanup = Get-PlainDirectory $staging.FullName
    if ($cleanup.Parent.FullName -ceq $parent.FullName -and $cleanup.Name -cmatch '^\.phantom-package-[0-9a-f]{32}$') {
        [IO.Directory]::Delete($cleanup.FullName, $true)
    }
}
