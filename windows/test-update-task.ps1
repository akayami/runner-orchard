#Requires -RunAsAdministrator
# Exercises the real Task Scheduler without accessing the Orchard installation.
param([string]$LogPath)
$ErrorActionPreference = 'Stop'
if ($LogPath) { Start-Transcript -Path $LogPath }
. (Join-Path $PSScriptRoot 'update-task.ps1')
$name = 'RunnerOrchardUpdateTest-' + [Guid]::NewGuid().ToString('N')
$dir = Join-Path ([IO.Path]::GetTempPath()) $name
$first = Join-Path $dir 'first.txt'
$second = Join-Path $dir 'second.txt'
$cmd = Join-Path $env:SystemRoot 'System32\cmd.exe'
New-Item -ItemType Directory -Path $dir | Out-Null

function Wait-SystemReport($file) {
    $deadline = (Get-Date).AddSeconds(60)
    do {
        if (Test-Path -LiteralPath $file) {
            $report = Get-Content -LiteralPath $file -Raw
            if ($report -match 'S-1-5-18') { return }
        }
        Start-Sleep -Milliseconds 500
    } while ((Get-Date) -lt $deadline)
    throw "Scheduled update did not execute as SYSTEM: $file"
}

try {
    # Keep the first task alive while its own registration is switched, just
    # as the real updater does after a successful health check.
    $arguments = '/d /c whoami /user /fo csv /nh > "' + $first + '" & ping -n 10 127.0.0.1 > nul'
    Register-OrchardUpdateTask -Name $name -Executable $cmd -Arguments $arguments -WorkingDirectory $dir
    $task = Get-ScheduledTask -TaskName $name
    if ($task.Principal.LogonType -ne 'ServiceAccount' -or $task.Principal.RunLevel -ne 'Highest' -or
        $task.Settings.MultipleInstances -ne 'IgnoreNew' -or !$task.Settings.StartWhenAvailable -or
        $task.Settings.DisallowStartIfOnBatteries -or $task.Settings.StopIfGoingOnBatteries -or
        @($task.Triggers | Where-Object { $_.Repetition.Interval -eq 'PT1H' }).Count -ne 1) {
        throw 'Unattended scheduler configuration is incorrect.'
    }
    Start-ScheduledTask -TaskName $name
    Wait-SystemReport $first
    if ((Get-ScheduledTask -TaskName $name).State -ne 'Running') { throw 'The original update task did not remain running.' }
    # Exercise the same in-place task-action switch used by the Go updater.
    $next = '"' + $cmd + '" /d /c whoami /user /fo csv /nh > "' + $second + '"'
    & schtasks.exe /Change /TN $name /TR $next | Out-Host
    if ($LASTEXITCODE -ne 0) { throw 'Could not switch the scheduled updater action.' }
    $deadline = (Get-Date).AddSeconds(20)
    while ((Get-ScheduledTask -TaskName $name).State -eq 'Running') {
        if ((Get-Date) -ge $deadline) { throw 'The previous updater action did not exit.' }
        Start-Sleep -Milliseconds 500
    }
    Start-ScheduledTask -TaskName $name
    Wait-SystemReport $second
    Write-Host 'SYSTEM scheduled updater registration, execution and action switching passed.'
} finally {
    if (Get-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue) {
        Unregister-ScheduledTask -TaskName $name -Confirm:$false
    }
    foreach ($file in $first,$second) {
        if (Test-Path -LiteralPath $file) { Remove-Item -LiteralPath $file -Force }
    }
    if (Test-Path -LiteralPath $dir) { Remove-Item -LiteralPath $dir }
    if ($LogPath) { Stop-Transcript }
}
