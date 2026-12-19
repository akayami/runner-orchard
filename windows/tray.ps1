# Compatibility entry point for existing Windows tray shortcuts. The GUI is
# provided by the native tray in the currently active signed release.
$ErrorActionPreference = 'Stop'
$root = Join-Path $env:ProgramData 'RunnerOrchard'
$run = Get-ItemProperty -LiteralPath 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run' -Name RunnerOrchard -ErrorAction SilentlyContinue
$tray = if ($run.RunnerOrchard) { $run.RunnerOrchard.Trim('"') } else { Join-Path $root 'orchard-tray.exe' }
$tray = [IO.Path]::GetFullPath($tray)
if (!$tray.StartsWith($root + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase) -or
    [IO.Path]::GetFileName($tray) -ne 'orchard-tray.exe' -or !(Test-Path -LiteralPath $tray -PathType Leaf)) {
    throw 'The native Orchard tray is unavailable.'
}
Start-Process -FilePath $tray -WindowStyle Hidden
