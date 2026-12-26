# Run as administrator, in the folder that has hub-agent.exe and agent.json
$dir = Join-Path $env:ProgramFiles 'HubAgent'
New-Item -ItemType Directory -Force $dir | Out-Null
Stop-ScheduledTask -TaskName HubAgent -ErrorAction SilentlyContinue
Stop-Process -Name hub-agent -Force -ErrorAction SilentlyContinue
Copy-Item "$PSScriptRoot\hub-agent.exe", "$PSScriptRoot\agent.json" $dir -Force
icacls "$dir\agent.json" /inheritance:r /grant:r '*S-1-5-32-544:F' | Out-Null
$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
Register-ScheduledTask -TaskName HubAgent -Force `
  -Action (New-ScheduledTaskAction -Execute "$dir\hub-agent.exe") `
  -Trigger (New-ScheduledTaskTrigger -AtLogOn -User $user) `
  -Principal (New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Highest) `
  -Settings (New-ScheduledTaskSettingsSet -ExecutionTimeLimit 0 -RestartCount 99 -RestartInterval (New-TimeSpan -Minutes 1) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries)
Start-ScheduledTask -TaskName HubAgent
