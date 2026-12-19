[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [ValidatePattern('^[A-Za-z0-9][A-Za-z0-9.+_-]{0,63}$')]
    [string]$Version,
    [Parameter(Mandatory)]
    [string]$Output
)
$ErrorActionPreference = 'Stop'
$compiler = Join-Path $env:WINDIR 'Microsoft.NET\Framework64\v4.0.30319\csc.exe'
$versionSource = Join-Path ([IO.Path]::GetTempPath()) ('orchard-version-' + [Guid]::NewGuid().ToString('N') + '.cs')
$outputPath = [IO.Path]::GetFullPath($Output)
try {
    [IO.File]::WriteAllText($versionSource, "[assembly: System.Reflection.AssemblyInformationalVersion(`"$Version`")]", [Text.UTF8Encoding]::new($false))
    & $compiler /nologo /target:winexe /platform:x64 /codepage:65001 "/out:$outputPath" /r:System.Windows.Forms.dll /r:System.Drawing.dll /r:System.Web.Extensions.dll (Join-Path $PSScriptRoot 'tray.cs') $versionSource
    if ($LASTEXITCODE -ne 0) { throw 'Could not compile the native Orchard tray.' }
    $process = Start-Process -FilePath $outputPath -ArgumentList @('--check-version', $Version) -WindowStyle Hidden -Wait -PassThru
    if ($process.ExitCode -ne 0) { throw 'Native Orchard tray version check failed.' }
} finally {
    if (Test-Path -LiteralPath $versionSource) { Remove-Item -LiteralPath $versionSource -Force }
}
