# MCP Hub Agent 更新ツール (Windows / 管理者 PowerShell、またはスタートメニューの「MCP Hub Agent を更新」から)
#
#   .\update.ps1                  … 最新リリースに更新 (すでに最新なら何もしない)
#   .\update.ps1 -Check           … 今の版と最新リリースを表示するだけ
#   .\update.ps1 -Version v0.1.1  … 版を指定して更新
#   .\update.ps1 -Force           … 同じ版でも入れ直す
#   .\update.ps1 -Repo owner/name … リポジトリを変える (既定: DTT-JP/mcphub)
#
# やること:
#   1. 今の版 (version.txt と mcphub-agent.exe -version) と GitHub の latest Release のタグを比べる
#   2. mcphub-agent.exe (と入っていれば hubctl.exe) と SHA256SUMS.txt を取得し、SHA-256 を照合する
#   3. MCPHubAgent タスクとプロセスを止め、今の exe を %ProgramData%\mcphub-agent-backup\<日時>\ にバックアップ
#   4. 同じフォルダに作った一時ファイル経由で入れ替え (ACL はそのまま)、タスクを開始
#   5. 起動しなければ自動で元に戻す
#
# 触らないもの: config.json, token.dat (端末の登録と設定はそのまま残します)

param(
    [string]$Repo = 'DTT-JP/mcphub',
    [string]$Version = '',
    [switch]$Check,
    [switch]$Force,
    [switch]$NoPause
)

$ErrorActionPreference = 'Stop'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

if ($Repo -notmatch '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$') {
    throw ('無効なリポジトリ名です: ' + $Repo)
}
if ($Version -ne '' -and $Version -notmatch '^v?[0-9A-Za-z._-]+$') {
    throw ('無効なバージョン指定です: ' + $Version)
}

function Test-Admin {
    $p = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    return $p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

# 管理者でなければ UAC で昇格してやり直す (スタートメニューからは通常権限で始まるため)
if (-not (Test-Admin)) {
    Write-Host '管理者権限が必要です。UAC の確認が出たら「はい」を押してください...'
    $hostExe = (Get-Process -Id $PID).Path
    $fwd = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', ('"' + $PSCommandPath + '"'), '-Repo', ('"' + $Repo + '"'))
    if ($Version -ne '') { $fwd += @('-Version', ('"' + $Version + '"')) }
    if ($Check) { $fwd += '-Check' }
    if ($Force) { $fwd += '-Force' }
    if ($NoPause) { $fwd += '-NoPause' }
    try {
        $proc = Start-Process -FilePath $hostExe -Verb RunAs -ArgumentList ($fwd -join ' ') -Wait -PassThru
        exit $proc.ExitCode
    } catch {
        Write-Host '管理者権限に昇格できませんでした (UAC をキャンセルしたか、許可されませんでした)。'
        Read-Host 'Enter キーで閉じます' | Out-Null
        exit 1
    }
}

function Get-ExpectedHash {
    param([string]$SumsPath, [string]$Name)
    foreach ($line in Get-Content -Path $SumsPath) {
        $t = $line.Trim() -split '\s+'
        if ($t.Length -ge 2) {
            $n = $t[1].TrimStart('*')
            $h = $t[0].ToLower()
            if ($n -eq $Name -and $h -match '^[0-9a-f]{64}$') { return $h }
        }
    }
    return ''
}

# mcphub-agent.exe は GUI 版 (-H=windowsgui) なので、普通に & $Exe -version と書くと
# PowerShell が出力を待たずに次へ進む。標準出力をリダイレクトして確実に受け取る。
# 取れなければ exe に埋め込んだ FileVersion を見る (go-winres)。
function Get-AgentVersion {
    param([string]$Path)
    if (-not (Test-Path $Path)) { return '' }
    try {
        $psi = New-Object System.Diagnostics.ProcessStartInfo
        $psi.FileName = $Path
        $psi.Arguments = '-version'
        $psi.UseShellExecute = $false
        $psi.RedirectStandardOutput = $true
        $psi.RedirectStandardError = $true
        $psi.CreateNoWindow = $true
        $proc = [System.Diagnostics.Process]::Start($psi)
        $out = $proc.StandardOutput.ReadToEnd()
        if (-not $proc.WaitForExit(8000)) {
            try { $proc.Kill() } catch {}
            $out = ''
        }
        $line = ($out -split "`r?`n" | Where-Object { $_.Trim() -ne '' } | Select-Object -First 1)
        if ($line) { return $line.Trim() }
    } catch {
    }
    try {
        $vi = (Get-Item $Path).VersionInfo
        if ($vi -and $vi.FileVersion) { return ('mcphub-agent ' + $vi.FileVersion.Trim()) }
        if ($vi -and $vi.ProductVersion) { return ('mcphub-agent ' + $vi.ProductVersion.Trim()) }
    } catch {
    }
    return ''
}

# 同じフォルダに一時ファイルを作ってから入れ替える
# (フォルダの ACL・継承を引き継ぎ、ほぼ原子的に入れ替わる)
function Install-Replace {
    param([string]$Src, [string]$Dst)
    $dir = Split-Path -Parent $Dst
    $leaf = Split-Path -Leaf $Dst
    $tmp = Join-Path $dir ('.' + $leaf + '.new')
    Copy-Item -Path $Src -Destination $tmp -Force
    if (Test-Path $Dst) {
        try {
            [System.IO.File]::Replace($tmp, $Dst, $null)
            return
        } catch {
            Remove-Item -Path $tmp -Force -ErrorAction SilentlyContinue
            throw ('ファイルを原子的に入れ替えできませんでした: ' + $Dst + ' (' + $_.Exception.Message + ')')
        }
    }
    [System.IO.File]::Move($tmp, $Dst)
}

$exitCode = 0
try {
    $Dir = $PSScriptRoot
    $Exe = Join-Path $Dir 'mcphub-agent.exe'
    $Hubctl = Join-Path $Dir 'hubctl.exe'
    $VersionFile = Join-Path $Dir 'version.txt'
    $TaskName = 'MCPHubAgent'

    $current = ''
    if (Test-Path $VersionFile) {
        $current = (Get-Content -Path $VersionFile -Raw).Trim()
    }
    $agentVer = ''
    if (Test-Path $Exe) {
        try {
            $agentVer = Get-AgentVersion $Exe
        } catch {
            $agentVer = ''
        }
    }

    $target = $Version
    if ($target -eq '') {
        Write-Host "最新リリースを確認しています: https://github.com/$Repo/releases/latest"
        $headers = @{ 'User-Agent' = 'mcphub-agent-updater'; 'Accept' = 'application/vnd.github+json' }
        $rel = Invoke-RestMethod -Uri ('https://api.github.com/repos/' + $Repo + '/releases/latest') -Headers $headers -UseBasicParsing
        $target = [string]$rel.tag_name
        if ($target -eq '') { throw '最新リリースのタグを取得できませんでした' }
    }
    if (-not $target.StartsWith('v')) { $target = 'v' + $target }
    $targetVersion = $target.Substring(1)

    Write-Host ''
    Write-Host '== MCP Hub Agent の更新確認 =='
    if ($current -ne '') { Write-Host ('  いまの版     : ' + $current) } else { Write-Host '  いまの版     : 未記録' }
    if ($agentVer -ne '') { Write-Host ('  エージェント : ' + $agentVer) }
    Write-Host ('  入れ先       : ' + $target + ' (' + $Repo + ')')

    if ($Check) {
        if ($current -ne '' -and $current -eq $targetVersion) {
            Write-Host '[OK] すでに最新です。'
        } else {
            Write-Host ('更新があります: ' + $current + ' -> ' + $targetVersion)
        }
        return
    }

    if ($current -ne '' -and $current -eq $targetVersion -and -not $Force) {
        Write-Host '[OK] すでに最新です。入れ直すには -Force を付けてください。'
        return
    }
    if (-not (Test-Path $Exe)) {
        throw ('mcphub-agent.exe がありません: ' + $Exe + ' (先に mcphub-agent-setup.exe でインストールしてください)')
    }

    $stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
    $rand = [guid]::NewGuid().ToString('N')
    $tmpDir = Join-Path $env:TEMP ('mcphub-update-' + $stamp + '-' + $rand)
    New-Item -ItemType Directory -Force $tmpDir | Out-Null
    $base = 'https://github.com/' + $Repo + '/releases/download/' + $target
    $ProgressPreference = 'SilentlyContinue'
    Invoke-WebRequest -Uri ($base + '/SHA256SUMS.txt') -OutFile (Join-Path $tmpDir 'SHA256SUMS.txt') -UseBasicParsing
    Invoke-WebRequest -Uri ($base + '/mcphub-agent.exe') -OutFile (Join-Path $tmpDir 'mcphub-agent.exe') -UseBasicParsing
    $hasHubctl = Test-Path $Hubctl
    if ($hasHubctl) {
        Invoke-WebRequest -Uri ($base + '/hubctl.exe') -OutFile (Join-Path $tmpDir 'hubctl.exe') -UseBasicParsing
    }

    $files = @('mcphub-agent.exe')
    if ($hasHubctl) { $files += 'hubctl.exe' }
    foreach ($f in $files) {
        $exp = Get-ExpectedHash -SumsPath (Join-Path $tmpDir 'SHA256SUMS.txt') -Name $f
        if ($exp -eq '') { throw ('SHA256SUMS.txt に ' + $f + ' のハッシュがありません') }
        $act = (Get-FileHash -Path (Join-Path $tmpDir $f) -Algorithm SHA256).Hash.ToLower()
        if ($act -ne $exp) {
            throw ('SHA-256 が一致しません: ' + $f + ' (期待値 ' + $exp + ' / 実際 ' + $act + ')。ダウンロードしたファイルは信用できないため中止しました。')
        }
        Write-Host ('[OK] ' + $f + ' の SHA-256 を確認しました (' + $act + ')')
    }

    # タスクとプロセスを止める
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if ($null -ne $task) {
        Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue | Out-Null
    }
    Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 800

    # バックアップ (config.json / token.dat には触れない)
    $backupDir = Join-Path $env:ProgramData ('mcphub-agent-backup\' + $stamp)
    New-Item -ItemType Directory -Force $backupDir | Out-Null
    Copy-Item -Path $Exe -Destination (Join-Path $backupDir 'mcphub-agent.exe') -Force
    if ($hasHubctl) {
        Copy-Item -Path $Hubctl -Destination (Join-Path $backupDir 'hubctl.exe') -Force
    }
    Write-Host ('今のバイナリをバックアップしました: ' + $backupDir)

    function Restore-Backup {
        Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
        Start-Sleep -Milliseconds 500
        Install-Replace -Src (Join-Path $backupDir 'mcphub-agent.exe') -Dst $Exe
        if ($hasHubctl) {
            Install-Replace -Src (Join-Path $backupDir 'hubctl.exe') -Dst $Hubctl
        }
        if ($null -ne $task) {
            Start-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
        }
    }

    # 入れ替え (失敗時は必ずバックアップから戻す)
    try {
        Install-Replace -Src (Join-Path $tmpDir 'mcphub-agent.exe') -Dst $Exe
        if ($hasHubctl) {
            Install-Replace -Src (Join-Path $tmpDir 'hubctl.exe') -Dst $Hubctl
        }
    } catch {
        Write-Host ('[エラー] ファイルの入れ替えに失敗しました。前のバイナリに戻します: ' + $_.Exception.Message)
        Restore-Backup
        throw
    }

    # 新しい exe が動くか確かめる
    $newVer = ''
    try {
        $newVer = Get-AgentVersion $Exe
    } catch {
        $newVer = ''
    }
    if ($newVer -notmatch 'mcphub-agent') {
        Write-Host '[エラー] 新しい mcphub-agent.exe を起動できませんでした。前のバイナリに戻します...'
        Restore-Backup
        $exitCode = 1
    } else {
        # タスクを開始して、常駐しているか確かめる (端末が未登録なら常駐しないので確認しない)
        $paired = Test-Path (Join-Path $Dir 'token.dat')
        $started = $true
        if ($null -ne $task -and $paired) {
            Start-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
            $started = $false
            for ($i = 0; $i -lt 10; $i++) {
                Start-Sleep -Milliseconds 1000
                $procNow = Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue
                if ($null -ne $procNow) { $started = $true; break }
            }
        }
        if (-not $started) {
            Write-Host '[エラー] エージェントが起動しませんでした。前のバイナリに戻します...'
            Restore-Backup
            Start-Sleep -Seconds 2
            $procBack = Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue
            if ($null -ne $procBack) {
                Write-Host ('[注意] 前の版に戻しました。バックアップ: ' + $backupDir)
            } else {
                Write-Host ('[注意] 前の版に戻しましたが、起動を確認できません。バックアップ: ' + $backupDir)
            }
            $exitCode = 1
        } else {
            Set-Content -Path $VersionFile -Value $targetVersion -Encoding ASCII
            Write-Host ''
            Write-Host ('[OK] 更新が完了しました: ' + $current + ' -> ' + $targetVersion)
            Write-Host ('  エージェントの版: ' + $newVer)
            Write-Host ('  前のバイナリ: ' + $backupDir)
            Write-Host '  config.json と token.dat (端末の登録と設定) はそのまま残しています。'
        }
    }
    Remove-Item -Path $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
catch {
    Write-Host ('[エラー] ' + $_.Exception.Message)
    $exitCode = 1
}

if (-not $NoPause) {
    Read-Host 'Enter キーで閉じます' | Out-Null
}
exit $exitCode
