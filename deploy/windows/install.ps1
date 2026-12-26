# MCP Hub Agent インストーラー (Windows / 管理者 PowerShell で実行)
#
#   .\install.ps1                 … このフォルダの mcphub-agent.exe を Program Files に置いて常駐登録
#   .\install.ps1 -SkipCopy       … exe のコピーを飛ばす(Inno Setup のインストーラーから呼ぶ用)
#   .\install.ps1 -NoStart        … タスク登録だけして起動しない
#
# やること:
#   1. 管理者権限の確認
#   2. C:\Program Files\MCPHubAgent\ に配置し、ACL を管理者と SYSTEM だけにする(トークンを守る)
#   3. タスクスケジューラに「ログオン時に最上位の特権で起動」を登録する
#   4. 起動する
#
# 配置のあと、管理者 PowerShell で次を1回だけ実行して端末を登録する:
#   & "C:\Program Files\MCPHubAgent\mcphub-agent.exe" -pair https://hub.example.com
# 表示された 8 文字のコードを、持ち主が hubctl で承認する:
#   hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}'

param(
    [switch]$SkipCopy,
    [switch]$NoStart
)

$ErrorActionPreference = 'Stop'

$Principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $Principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw '管理者権限で実行してください (PowerShell を「管理者として実行」)'
}

$Dir = Join-Path $env:ProgramFiles 'MCPHubAgent'
$TaskName = 'MCPHubAgent'
$Exe = Join-Path $Dir 'mcphub-agent.exe'

# 既存のタスクとプロセスを止める
Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue | Out-Null
Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue

New-Item -ItemType Directory -Force $Dir | Out-Null

if (-not $SkipCopy) {
    $Src = Join-Path $PSScriptRoot 'mcphub-agent.exe'
    if (-not (Test-Path $Src)) {
        throw "mcphub-agent.exe が見つかりません: $Src"
    }
    Copy-Item $Src $Exe -Force
}

# ACL を管理者と SYSTEM だけにする(継承を切る)
$Admins = '*S-1-5-32-544'   # BUILTIN\Administrators
$System = '*S-1-5-18'       # NT AUTHORITY\SYSTEM
icacls $Dir /inheritance:r /grant:r "${Admins}:(OI)(CI)F" "${System}:(OI)(CI)F" | Out-Null
icacls $Exe /inheritance:r /grant:r "${Admins}:(RX)" "${System}:(RX)" | Out-Null
Get-ChildItem $Dir -File | ForEach-Object {
    icacls $_.FullName /inheritance:r /grant:r "${Admins}:F" "${System}:F" | Out-Null
}

# サインイン中の本人が「最上位の特権」で起動するようタスクを登録する
$User = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$Action = New-ScheduledTaskAction -Execute $Exe
$Trigger = New-ScheduledTaskTrigger -AtLogOn -User $User
$TaskPrincipal = New-ScheduledTaskPrincipal -UserId $User -LogonType Interactive -RunLevel Highest
$Settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit 0 -RestartCount 99 -RestartInterval (New-TimeSpan -Minutes 1) `
    -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -MultipleInstances IgnoreNew
Register-ScheduledTask -TaskName $TaskName -Action $Action -Trigger $Trigger -Principal $TaskPrincipal -Settings $Settings -Force | Out-Null

Write-Host ''
Write-Host '登録しました:' $Dir
Write-Host 'タスクスケジューラ:' $TaskName '(ログオン時に最上位の特権で起動)'

if (-not (Test-Path (Join-Path $Dir 'token.dat'))) {
    Write-Host ''
    Write-Host '次に、端末を登録してください(管理者 PowerShell で1回だけ):'
    Write-Host "  & `"$Exe`" -pair https://hub.example.com"
    Write-Host '表示されたコードを持ち主が承認します:'
    Write-Host '  hubctl POST /api/admin/pairing/approve ''{"code":"XXXXXXXX"}'''
}

if (-not $NoStart) {
    Start-ScheduledTask -TaskName $TaskName
    Write-Host 'エージェントを起動しました(通知領域のアイコンを右クリックで停止/終了)。'
}
