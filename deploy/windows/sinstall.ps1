# sMCPHub Agent インストーラー (Windows / 管理者 PowerShell で実行)
#
#   .\sinstall.ps1                         … このフォルダの sagent.exe を Program Files に置いて常駐登録
#   .\sinstall.ps1 -Dir 'D:\Apps\MCPHub'   … インストール先を変える
#   .\sinstall.ps1 -SkipCopy               … exe のコピーを飛ばす(Inno Setup のインストーラーから呼ぶ用)
#   .\sinstall.ps1 -NoAcl                  … ACL 制限処理を飛ばす (snp_state.json / token.dat の保護はファイル ACL 頼みのため非推奨)
#   .\sinstall.ps1 -NoTask                 … タスクスケジューラへの登録を飛ばす
#   .\sinstall.ps1 -NoStart                … 起動しない
#
# やること:
#   1. 管理者権限の確認
#   2. インストール先 (既定: C:\Program Files\sMCPHub) に配置し、機密ファイルのみ管理者と SYSTEM 限定 ACL にする
#      (フォルダ・exe・スクリプトは一般ユーザーが起動できるよう Users:(RX) を許可。
#       インストール時点でまだ無い snp_state.json / token.dat / config.json / agent.log は、エージェントが作成時に同じ ACL を設定する)
#   3. タスクスケジューラに「ログオン時に最上位の特権で起動」を登録する (実ログオンユーザーを優先。
#      ACL 制限時は管理者/SYSTEM 限定の機密ファイルを読めるアカウントに限る)
#   4. 端末が登録済みなら起動する(未登録なら登録後に起動する)
#
# 配置のあと、端末を登録するにはスタートメニューの「sMCPHub Agent」を起動するか、管理者 PowerShell で次を1回だけ実行:
#   & "<インストール先>\sagent.exe" -pair https://hub.example.com
# 表示された pairing_id と確認コードを、持ち主が shubctl で承認する:
#   shubctl snp approve <pairing_id> <コード>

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
    $Dir = Join-Path $env:ProgramFiles 'sMCPHub'
}
$Dir = [System.IO.Path]::GetFullPath($Dir)
$TaskName = 'sMCPHub-Agent'
$Exe = Join-Path $Dir 'sagent.exe'

function Resolve-InteractiveUser {
    try {
        $cs = Get-CimInstance -ClassName Win32_ComputerSystem -ErrorAction Stop
        if ($cs -and -not [string]::IsNullOrWhiteSpace($cs.UserName)) {
            return $cs.UserName
        }
    } catch {}
    try {
        $exp = Get-CimInstance -ClassName Win32_Process -Filter "Name='explorer.exe'" -ErrorAction Stop | Select-Object -First 1
        if ($exp) {
            $owner = Invoke-CimMethod -InputObject $exp -MethodName GetOwner -ErrorAction Stop
            if ($owner -and -not [string]::IsNullOrWhiteSpace($owner.User)) {
                if (-not [string]::IsNullOrWhiteSpace($owner.Domain)) {
                    return "$($owner.Domain)\$($owner.User)"
                }
                return $owner.User
            }
        }
    } catch {}
    return [Security.Principal.WindowsIdentity]::GetCurrent().Name
}

# アカウントが管理者 (インストール実行中の昇格アカウント自身、またはローカルの
# Administrators グループ S-1-5-32-544 のメンバー。入れ子のグループも辿る) かを返す。
# ACL 制限時 (hardacl) は管理者/SYSTEM 限定の config.json / snp_state.json / token.dat を
# 読めない標準ユーザーに常駐タスクを紐づけないために使う。
function Test-IsAdministratorUser {
    param([string]$Account)
    if ([string]::IsNullOrWhiteSpace($Account)) { return $false }
    if ($Account -ieq [Security.Principal.WindowsIdentity]::GetCurrent().Name) { return $true }
    $TargetSid = $null
    try {
        $TargetSid = (New-Object System.Security.Principal.NTAccount($Account)).Translate([System.Security.Principal.SecurityIdentifier]).Value
    } catch {
        return $false
    }
    if ([string]::IsNullOrWhiteSpace($TargetSid)) { return $false }
    $Queue = New-Object System.Collections.Queue
    $Queue.Enqueue('S-1-5-32-544')
    $Seen = @{}
    while ($Queue.Count -gt 0) {
        $GroupSid = [string]$Queue.Dequeue()
        if ($Seen.ContainsKey($GroupSid)) { continue }
        $Seen[$GroupSid] = $true
        try {
            $GroupSidObj = New-Object System.Security.Principal.SecurityIdentifier($GroupSid)
            $Members = Get-LocalGroupMember -SID $GroupSidObj -ErrorAction Stop
        } catch {
            continue
        }
        foreach ($M in $Members) {
            if ($null -eq $M.SID) { continue }
            if ($M.SID.Value -eq $TargetSid) { return $true }
            if ($M.ObjectClass -eq 'Group') { $Queue.Enqueue([string]$M.SID.Value) }
        }
    }
    return $false
}

# 既存のタスクとプロセスを確実に止める (#66)。
# タスク停止 → 通常終了 (WM_CLOSE) → taskkill /F /T → 終了確認を繰り返す。
# 止められないときは例外にする (途中でファイルを壊さないため)。
function Test-AgentProcessRunning {
    return $null -ne (Get-Process -Name 'sagent' -ErrorAction SilentlyContinue)
}

function Stop-AgentProcess {
    param([int]$TimeoutSec = 15)
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if ($null -ne $task) {
        Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue | Out-Null
    }
    if (-not (Test-AgentProcessRunning)) { return }
    try { & taskkill.exe /IM 'sagent.exe' 2>$null | Out-Null } catch { }
    $graceDeadline = (Get-Date).AddSeconds([Math]::Max(2, [int]($TimeoutSec / 3)))
    while ((Get-Date) -lt $graceDeadline) {
        if (-not (Test-AgentProcessRunning)) { return }
        Start-Sleep -Milliseconds 250
    }
    for ($i = 0; $i -lt 3; $i++) {
        if (-not (Test-AgentProcessRunning)) { return }
        Get-Process -Name 'sagent' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
        try { & taskkill.exe /F /T /IM 'sagent.exe' 2>$null | Out-Null } catch { }
        Start-Sleep -Milliseconds 500
    }
    $deadline = (Get-Date).AddSeconds([Math]::Max(2, $TimeoutSec))
    while ((Get-Date) -lt $deadline) {
        if (-not (Test-AgentProcessRunning)) { return }
        Start-Sleep -Milliseconds 250
    }
    if (Test-AgentProcessRunning) {
        throw '常駐している sagent.exe を停止できませんでした。タスク マネージャーまたは管理者 PowerShell で "taskkill /F /T /IM sagent.exe" を実行してから、もう一度お試しください。'
    }
}

# 既存のタスクとプロセスを止める
Stop-AgentProcess

New-Item -ItemType Directory -Force $Dir | Out-Null

if (-not $SkipCopy) {
    $Src = Join-Path $PSScriptRoot 'sagent.exe'
    if (-not (Test-Path $Src)) {
        throw "sagent.exe が見つかりません: $Src"
    }
    Copy-Item $Src $Exe -Force
}
if (-not (Test-Path $Exe)) {
    throw "sagent.exe がありません: $Exe"
}

if (-not $NoAcl) {
    # ACL を「機密」と「実行に必要」に分離する:
    # - フォルダと実行ファイル/スクリプト: Admins/SYSTEM に F、Users に RX (通常ユーザーが起動・UAC 昇格可能)
    # - 機密ファイル (snp_state.json / token.dat / config.json / agent.log): Admins/SYSTEM の F のみ
    $Admins = '*S-1-5-32-544'   # BUILTIN\Administrators
    $System = '*S-1-5-18'       # NT AUTHORITY\SYSTEM
    $Users  = '*S-1-5-32-545'   # BUILTIN\Users
    $SecretNames = @('snp_state.json', 'token.dat', 'config.json', 'agent.log')

    icacls $Dir /inheritance:r /grant:r "${Admins}:(OI)(CI)F" "${System}:(OI)(CI)F" "${Users}:(OI)(CI)RX" | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "icacls でフォルダの権限設定に失敗しました: $Dir" }

    icacls $Exe /inheritance:r /grant:r "${Admins}:F" "${System}:F" "${Users}:(RX)" | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "icacls で実行ファイルの権限設定に失敗しました: $Exe" }

    Get-ChildItem $Dir -File | ForEach-Object {
        if ($SecretNames -contains $_.Name.ToLowerInvariant()) {
            icacls $_.FullName /inheritance:r /grant:r "${Admins}:F" "${System}:F" | Out-Null
        } elseif ($_.Name -ieq 'sagent.exe') {
            return
        } else {
            icacls $_.FullName /inheritance:r /grant:r "${Admins}:F" "${System}:F" "${Users}:(RX)" | Out-Null
        }
        if ($LASTEXITCODE -ne 0) { throw "icacls でファイルの権限設定に失敗しました: $($_.FullName)" }
    }
    Write-Host 'アクセス権を設定しました (機密ファイルは管理者と SYSTEM のみ、実行ファイルは Users 読取可):' $Dir
} else {
    Write-Warning '注意: -NoAcl が指定されたため snp_state.json / token.dat 等の ACL 制限を行っていません (DPAPI LOCAL_MACHINE は同一 PC の他ユーザーも復号可能です)。'
}

$TaskUserLoggedOn = $true
if (-not $NoTask) {
    # 別管理者の資格情報で UAC 昇格した場合でも、対話ログオン中の実ユーザーにタスクを紐づける。
    # ただし ACL 制限時 (hardacl) は、管理者/SYSTEM 限定にした config.json / snp_state.json / token.dat を
    # 読めない標準ユーザーに紐づけるとログオン時に読み込みで失敗する (Codex P2: PR #46)。
    # その場合はインストールに使った管理者アカウントへ紐づける。
    $User = Resolve-InteractiveUser
    if (-not $NoAcl -and -not (Test-IsAdministratorUser $User)) {
        $AdminUser = [Security.Principal.WindowsIdentity]::GetCurrent().Name
        Write-Warning ("ログオン中のユーザー '$User' は管理者ではないため、管理者と SYSTEM だけに制限された config.json / snp_state.json / token.dat を読み取れません。")
        Write-Warning ("タスクの登録先を、インストールに使った管理者アカウント '$AdminUser' に変更します (このアカウントでログオンすると自動起動します)。")
        $User = $AdminUser
        # Interactive ログオンのタスクはそのユーザーのログオンセッションが無いと起動できないので、
        # 今のセッションとは別アカウントになったことを覚えておく (Codex P2: PR #47)。
        $TaskUserLoggedOn = $false
    }
    $Action = New-ScheduledTaskAction -Execute $Exe -Argument "-dir `"$Dir`""
    $Trigger = New-ScheduledTaskTrigger -AtLogOn -User $User
    $TaskPrincipal = New-ScheduledTaskPrincipal -UserId $User -LogonType Interactive -RunLevel Highest
    $Settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit 0 -RestartCount 99 -RestartInterval (New-TimeSpan -Minutes 1) `
        -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -MultipleInstances IgnoreNew
    Register-ScheduledTask -TaskName $TaskName -Action $Action -Trigger $Trigger -Principal $TaskPrincipal -Settings $Settings -Force | Out-Null
    Write-Host 'タスクスケジューラ登録ユーザー:' $User
}

Write-Host ''
Write-Host '登録しました:' $Dir
if (-not $NoTask) {
    Write-Host 'タスクスケジューラ:' $TaskName '(ログオン時に最上位の特権で起動)'
}

$Paired = (Test-Path (Join-Path $Dir 'snp_state.json')) -or (Test-Path (Join-Path $Dir 'token.dat'))
if (-not $NoStart -and -not $NoTask) {
    if ($Paired) {
        if ($TaskUserLoggedOn) {
            Start-ScheduledTask -TaskName $TaskName
            Write-Host 'エージェントを起動しました(通知領域のアイコンを右クリックで停止/終了)。'
        } else {
            Write-Host "タスクの登録先 '$User' は今ログオンしていないため、ここでは起動しません。このアカウントでログオンすると自動起動します。"
        }
    } else {
        Write-Host '端末の登録がまだなので、ここでは起動しません。登録が終わると起動します。'
    }
}

if (-not $Paired) {
    Write-Host ''
    Write-Host '次に、端末を登録してください(管理者 PowerShell で1回だけ):'
    Write-Host "  & `"$Exe`" -pair https://hub.example.com"
    Write-Host 'ペアリング画面に表示されたコードを持ち主が承認します:'
    Write-Host '  shubctl snp approve <pairing_id> <コード>'
}
