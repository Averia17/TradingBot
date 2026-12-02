$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$installer = Join-Path $PSScriptRoot 'install_prod_config.ps1'
$reader = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
$fixture = Join-Path ([IO.Path]::GetTempPath()) ('tradingbot-config-test-' + [Guid]::NewGuid().ToString('N'))
$stage = Join-Path $fixture 'stage'
[void] [IO.Directory]::CreateDirectory((Join-Path $stage 'config'))
$utf8 = [Text.UTF8Encoding]::new($false)

function Fixture-File([string] $Relative, [string] $Content) {
    $path = Join-Path $stage $Relative
    [IO.File]::WriteAllText($path, $Content, $utf8)
    return @{ relative_path = $Relative; sha256 = (Get-FileHash -LiteralPath $path).Hash.ToLowerInvariant() }
}

function Fixture-Manifest([object[]] $Entries) {
    $path = Join-Path $stage 'manifest.json'
    $manifest = @{ schema_version = '1'; release_id = 'release-synthetic'; files = $Entries }
    [IO.File]::WriteAllText($path, ($manifest | ConvertTo-Json -Compress -Depth 6), $utf8)
    return (Get-FileHash -LiteralPath $path).Hash.ToLowerInvariant()
}

function Assert-Rejected([scriptblock] $Action, [string] $Message) {
    $failure = $null
    try { & $Action | Out-Null } catch { $failure = $_ }
    if ($null -eq $failure -or $failure.Exception.Message -notlike "*$Message*") {
        throw "Expected installer refusal: $Message"
    }
}

try {
    $envFile = Fixture-File 'production.env' 'SYNTHETIC_PROD_VALUE=fixture'
    $config = Fixture-File 'config/client.json' '{}'
    $hash = Fixture-Manifest @($envFile, $config)
    $result = & $installer -StageDirectory $stage -ExpectedManifestSha256 $hash -ReaderSid $reader -ValidateOnly |
        ConvertFrom-Json
    if ($result.installed -or $result.file_count -ne 2 -or $result.release_id -cne 'release-synthetic' -or
            $result.env_file -cne 'C:\ProgramData\TradingBot-ProdConfig\release-synthetic\production.env') {
        throw 'Unexpected validation result.'
    }
    Assert-Rejected {
        & $installer -StageDirectory $stage -ExpectedManifestSha256 ('0' * 64) -ReaderSid $reader -ValidateOnly
    } 'manifest size or SHA-256'

    [void] (Fixture-File 'config/client.json' '{"changed":true}')
    Assert-Rejected {
        & $installer -StageDirectory $stage -ExpectedManifestSha256 $hash -ReaderSid $reader -ValidateOnly
    } 'staged file SHA-256'

    $duplicate = @{ relative_path = 'PRODUCTION.ENV'; sha256 = $envFile.sha256 }
    $hash = Fixture-Manifest @($envFile, $duplicate)
    Assert-Rejected {
        & $installer -StageDirectory $stage -ExpectedManifestSha256 $hash -ReaderSid $reader -ValidateOnly
    } 'Duplicate staging manifest path'

    $badPath = @{ relative_path = '../outside.json'; sha256 = $config.sha256 }
    $hash = Fixture-Manifest @($envFile, $badPath)
    Assert-Rejected {
        & $installer -StageDirectory $stage -ExpectedManifestSha256 $hash -ReaderSid $reader -ValidateOnly
    } 'normal Windows filename'

    $junction = Join-Path $fixture 'link'
    $hash = Fixture-Manifest @($envFile)
    [void] (New-Item -ItemType Junction -Path $junction -Target $stage)
    try {
        Assert-Rejected {
            & $installer -StageDirectory $junction -ExpectedManifestSha256 $hash -ReaderSid $reader -ValidateOnly
        } 'not a physical path'
    } finally { [IO.Directory]::Delete($junction) }

    # Exercise both managed ACL overloads on a disposable directory using the
    # current unprivileged user as the synthetic privileged identity.
    . $installer -StageDirectory $stage -ExpectedManifestSha256 $hash -ReaderSid $reader -ValidateOnly | Out-Null
    $admin = [Security.Principal.WindowsIdentity]::GetCurrent().User
    $reader = [Security.Principal.SecurityIdentifier]::new('S-1-5-19')
    $aclFixture = Join-Path $fixture 'protected'
    $directoryAcl = New-ProtectedSecurity $true
    New-ProtectedDirectory $aclFixture $directoryAcl
    if ($handleApi::GetFileAttributesW($aclFixture) -eq [uint32]::MaxValue) {
        throw 'Protected fixture directory could not be found.'
    }
    Assert-ProtectedAccess $aclFixture $directoryAcl
    $fileAcl = New-ProtectedSecurity $false
    $aclFile = Join-Path $aclFixture 'synthetic.bin'
    $stream = New-ProtectedFile $aclFile $fileAcl
    try {
        $stream.WriteByte(42)
        $stream.Flush($true)
        if ((Get-StreamSha256 $stream) -cne '684888c0ebb17f374298b65ee2807526c066094c701bcc7ebbe1c1095f494fc1') {
            throw 'Protected fixture file did not support write and verification.'
        }
    } finally { $stream.Dispose() }
    Assert-ProtectedAccess $aclFile $fileAcl

    'Production configuration staging checks passed.'
} finally {
    if ([IO.Directory]::Exists($fixture)) {
        $resolved = (Resolve-Path -LiteralPath $fixture).ProviderPath
        if ($resolved -ceq [IO.Path]::GetFullPath($fixture) -and
                [IO.Path]::GetFileName($resolved) -cmatch '^tradingbot-config-test-[0-9a-f]{32}$') {
            Remove-Item -LiteralPath $resolved -Recurse -Force
        }
    }
}
