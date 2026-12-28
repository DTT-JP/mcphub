# MCP Hub Agent インストーラー (Windows / 管理者 PowerShell で実行)
#
#   .\install.ps1                          … このフォルダの mcphub-agent.exe を Program Files に置いて常駐登録
#   .\install.ps1 -Dir 'D:\Apps\MCPHub'    … インストール先を変える
#   .\install.ps1 -SkipCopy                … exe のコピーを飛ばす(Inno Setup のインストーラーから呼ぶ用)
#   .\install.ps1 -NoAcl                   … ACL を管理者と SYSTEM だけにする処理を飛ばす
#   .\install.ps1 -NoTask                  … タスクスケジューラへの登録を飛ばす
#   .\install.ps1 -NoStart                 … 起動しない
#
# やること:
#   1. 管理者権限の確認
#   2. インストール先 (既定: C:\Program Files\MCPHubAgent) に配置し、ACL を管理者と SYSTEM だけにする(トークンを守る)
#   3. タスクスケジューラに「ログオン時に最上位の特権で起動」を登録する
#   4. 端末が登録済みなら起動する(未登録なら登録後に起動する)
#
# 配置のあと、管理者 PowerShell で次を1回だけ実行して端末を登録する:
#   & "<インストール先>\mcphub-agent.exe" -pair https://hub.example.com
# 表示されたコードを、持ち主が hubctl で承認する:
#   hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}'

param(
    [string]$Dir = '',
    [switch]$SkipCopy,
    [switch]$NoAcl,
    [switch]$NoTask,
    [switch]$NoStart
)

$ErrorActionPreference = 'Stop'

$Principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $Principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw '管理者権限で実行してください (PowerShell を「管理者として実行」)'
}

if ([string]::IsNullOrWhiteSpace($Dir)) {
    $Dir = Join-Path $env:ProgramFiles 'MCPHubAgent'
}
$Dir = [System.IO.Path]::GetFullPath($Dir)
$TaskName = 'MCPHubAgent'
$Exe = Join-Path $Dir 'mcphub-agent.exe'

# 既存のタスクとプロセスを止める
if (-not $NoTask) {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue | Out-Null
}
Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 300

New-Item -ItemType Directory -Force $Dir | Out-Null

if (-not $SkipCopy) {
    $Src = Join-Path $PSScriptRoot 'mcphub-agent.exe'
    if (-not (Test-Path $Src)) {
        throw "mcphub-agent.exe が見つかりません: $Src"
    }
    Copy-Item $Src $Exe -Force
}
if (-not (Test-Path $Exe)) {
    throw "mcphub-agent.exe がありません: $Exe"
}

if (-not $NoAcl) {
    # ACL を管理者と SYSTEM だけにする(継承を切る)
    $Admins = '*S-1-5-32-544'   # BUILTIN\Administrators
    $System = '*S-1-5-18'       # NT AUTHORITY\SYSTEM
    icacls $Dir /inheritance:r /grant:r "${Admins}:(OI)(CI)F" "${System}:(OI)(CI)F" | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "icacls でフォルダの権限設定に失敗しました: $Dir" }
    icacls $Exe /inheritance:r /grant:r "${Admins}:(RX)" "${System}:(RX)" | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "icacls で実行ファイルの権限設定に失敗しました: $Exe" }
    Get-ChildItem $Dir -File | ForEach-Object {
        icacls $_.FullName /inheritance:r /grant:r "${Admins}:F" "${System}:F" | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "icacls でファイルの権限設定に失敗しました: $($_.FullName)" }
    }
    Write-Host 'アクセス権を管理者と SYSTEM だけにしました:' $Dir
}

if (-not $NoTask) {
    # サインイン中の本人が「最上位の特権」で起動するようタスクを登録する
    $User = [Security.Principal.WindowsIdentity]::GetCurrent().Name
    $Action = New-ScheduledTaskAction -Execute $Exe -Argument "-dir `"$Dir`""
    $Trigger = New-ScheduledTaskTrigger -AtLogOn -User $User
    $TaskPrincipal = New-ScheduledTaskPrincipal -UserId $User -LogonType Interactive -RunLevel Highest
    $Settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit 0 -RestartCount 99 -RestartInterval (New-TimeSpan -Minutes 1) `
        -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -MultipleInstances IgnoreNew
    Register-ScheduledTask -TaskName $TaskName -Action $Action -Trigger $Trigger -Principal $TaskPrincipal -Settings $Settings -Force | Out-Null
}

Write-Host ''
Write-Host '登録しました:' $Dir
if (-not $NoTask) {
    Write-Host 'タスクスケジューラ:' $TaskName '(ログオン時に最上位の特権で起動)'
}

$Paired = Test-Path (Join-Path $Dir 'token.dat')
if (-not $NoStart -and -not $NoTask) {
    if ($Paired) {
        Start-ScheduledTask -TaskName $TaskName
        Write-Host 'エージェントを起動しました(通知領域のアイコンを右クリックで停止/終了)。'
    } else {
        Write-Host '端末の登録がまだなので、ここでは起動しません。登録が終わると起動します。'
    }
}

if (-not $Paired) {
    Write-Host ''
    Write-Host '次に、端末を登録してください(管理者 PowerShell で1回だけ):'
    Write-Host "  & `"$Exe`" -pair https://hub.example.com"
    Write-Host 'ペアリング画面に表示されたコードを持ち主が承認します:'
    Write-Host '  hubctl approve <コード>'
}
