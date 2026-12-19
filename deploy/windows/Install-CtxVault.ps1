<#
.SYNOPSIS
  Installs CtxVault as a scheduled task that starts at boot and restarts on failure.

.EXAMPLE
  .\Install-CtxVault.ps1 -BinPath C:\ctxvault\ctxvault.exe -ConfigPath C:\ctxvault\ctxvault.yaml

  Create the configuration first:  C:\ctxvault\ctxvault.exe init --dir C:\ctxvault
  Remove:                          .\Install-CtxVault.ps1 -Uninstall
#>
param(
    [string]$BinPath = "C:\ctxvault\ctxvault.exe",
    [string]$ConfigPath = "C:\ctxvault\ctxvault.yaml",
    [string]$TaskName = "CtxVault",
    [switch]$Uninstall
)
$ErrorActionPreference = "Stop"

if ($Uninstall) {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
    Write-Host "Removed scheduled task $TaskName"
    return
}
if (-not (Test-Path $BinPath)) { throw "ctxvault.exe not found at $BinPath" }
if (-not (Test-Path $ConfigPath)) { throw "Configuration not found at $ConfigPath (run: ctxvault.exe init --dir <folder>)" }

& $BinPath check --config $ConfigPath
if ($LASTEXITCODE -ne 0) { throw "The configuration has problems; fix them first." }

$action = New-ScheduledTaskAction -Execute $BinPath -Argument "serve --config `"$ConfigPath`"" -WorkingDirectory (Split-Path $ConfigPath)
$trigger = New-ScheduledTaskTrigger -AtStartup
$settings = New-ScheduledTaskSettingsSet -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -StartWhenAvailable -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
$principal = New-ScheduledTaskPrincipal -UserId "NT AUTHORITY\NETWORK SERVICE" -LogonType ServiceAccount
Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName $TaskName
Write-Host "CtxVault is registered as scheduled task $TaskName and started."
Write-Host "Grant NETWORK SERVICE write access to the data_dir set in $ConfigPath."
