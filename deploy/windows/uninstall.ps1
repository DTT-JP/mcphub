# MCP Hub Agent アンインストーラー (管理者 PowerShell で実行)
#
#   .\uninstall.ps1                          … プロセス停止・タスク削除・exe 削除(トークンと設定は残す)
#   .\uninstall.ps1 -Dir 'D:\Apps\MCPHub'    … インストール先を指定する(既定: Program Files\MCPHubAgent)
#   .\uninstall.ps1 -PurgeToken              … トークン(token.dat)と config.json も消す
#   .\uninstall.ps1 -RemoveAll               … フォルダごと消す
#   .\uninstall.ps1 -SkipExeRemoval          … Inno Setup のアンインストーラーから呼ぶ用(exe 削除を任せる)
#
# 注意: トークンを消しても Hub 側の端末(主体)は残ります。
# 不要になったら Hub の持ち主が次のように失効させてください:
#   hubctl GET /api/admin/principals
#   hubctl POST /api/admin/stops '{"scope":"device","target":"<PCのID>"}'
#   (端末のトークンは DELETE /api/admin/tokens/{id} でも失効できます)

param(
    [string]$Dir = '',
    [switch]$PurgeToken,
    [switch]$RemoveAll,
    [switch]$SkipExeRemoval
)

$ErrorActionPreference = 'Stop'

$Principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $Principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw '管理者権限で実行してください'
}

if ([string]::IsNullOrWhiteSpace($Dir)) {
    $Dir = Join-Path $env:ProgramFiles 'MCPHubAgent'
}
$Dir = [System.IO.Path]::GetFullPath($Dir)
$TaskName = 'MCPHubAgent'
$Exe = Join-Path $Dir 'mcphub-agent.exe'

# 既存の常駐タスクと mcphub-agent.exe を確実に止める (#66)。
function Test-AgentProcessRunning {
    return $null -ne (Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue)
}

function Stop-AgentProcess {
    param([int]$TimeoutSec = 15)
    $task = Get-ScheduledTask -TaskName 'MCPHubAgent' -ErrorAction SilentlyContinue
    if ($null -ne $task) {
        Stop-ScheduledTask -TaskName 'MCPHubAgent' -ErrorAction SilentlyContinue | Out-Null
    }
    if (-not (Test-AgentProcessRunning)) { return }
    try { & taskkill.exe /IM 'mcphub-agent.exe' 2>$null | Out-Null } catch { }
    $graceDeadline = (Get-Date).AddSeconds([Math]::Max(2, [int]($TimeoutSec / 3)))
    while ((Get-Date) -lt $graceDeadline) {
        if (-not (Test-AgentProcessRunning)) { return }
        Start-Sleep -Milliseconds 250
    }
    for ($i = 0; $i -lt 3; $i++) {
        if (-not (Test-AgentProcessRunning)) { return }
        Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
        try { & taskkill.exe /F /T /IM 'mcphub-agent.exe' 2>$null | Out-Null } catch { }
        Start-Sleep -Milliseconds 500
    }
    $deadline = (Get-Date).AddSeconds([Math]::Max(2, $TimeoutSec))
    while ((Get-Date) -lt $deadline) {
        if (-not (Test-AgentProcessRunning)) { return }
        Start-Sleep -Milliseconds 250
    }
    if (Test-AgentProcessRunning) {
        throw '常駐している mcphub-agent.exe を停止できませんでした。タスク マネージャーまたは管理者 PowerShell で "taskkill /F /T /IM mcphub-agent.exe" を実行してから、もう一度お試しください。'
    }
}

Stop-AgentProcess
Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue | Out-Null

if ($PurgeToken -or $RemoveAll) {
    Remove-Item (Join-Path $Dir 'token.dat') -Force -ErrorAction SilentlyContinue
    Remove-Item (Join-Path $Dir 'config.json') -Force -ErrorAction SilentlyContinue
    Remove-Item (Join-Path $Dir 'agent.log') -Force -ErrorAction SilentlyContinue
}

if (-not $SkipExeRemoval) {
    Remove-Item $Exe -Force -ErrorAction SilentlyContinue
}

if ($RemoveAll) {
    $resolved = (Resolve-Path -Path $Dir -ErrorAction SilentlyContinue).Path
    if (-not $resolved -or $resolved -match '^[A-Za-z]:\?$' -or $resolved -eq $env:SystemRoot -or $resolved -eq $env:ProgramFiles) {
        throw "危険なパスのため -RemoveAll を中止しました: $Dir"
    }
    Remove-Item $resolved -Recurse -Force -ErrorAction SilentlyContinue
}

Write-Host 'MCP Hub Agent をアンインストールしました。'
if (-not ($PurgeToken -or $RemoveAll)) {
    Write-Host '端末トークンと設定は残しています(消す場合は -PurgeToken を付けて再実行)。'
}
