# sMCPHub Agent 更新ツール (Windows / 管理者 PowerShell、またはスタートメニューの「sMCPHub Agent を更新」から)
#
#   .\update.ps1                  … 最新リリースに更新 (すでに最新なら何もしない)
#   .\update.ps1 -Check           … 今の版と最新リリースを表示するだけ
#   .\update.ps1 -Version v0.1.1  … 版を指定して更新
#   .\update.ps1 -Force           … 同じ版でも入れ直す
#   .\update.ps1 -Repo owner/name … リポジトリを変える (既定: DTT-JP/mcphub)
#
# やること:
#   1. 今の版 (version.txt と sagent.exe -version) と GitHub の latest Release のタグを比べる
#   2. sagent.exe (と入っていれば shubctl.exe) と SHA256SUMS.txt・SHA256SUMS.txt.sig を取得し、
#      固定した Ed25519 公開鍵で SHA256SUMS.txt の署名を検証してから SHA-256 を照合する
#   3. sMCPHub タスクとプロセスを止め、今の exe を %ProgramData%\sagent-backup\<日時>\ にバックアップ
#   4. 同じフォルダに作った一時ファイル経由で入れ替え (ACL はそのまま)、タスクを開始
#   5. 起動しなければ自動で元に戻す
#
# 触らないもの: config.json, snp_state.json, token.dat (端末の登録と設定はそのまま残します)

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

# ---- 常駐プロセスの停止 (#66) ----
# Stop-Process -Force を投げっぱなしにせず、タスク停止 → 通常終了 (WM_CLOSE) →
# taskkill /F /T → プロセスが消えるまで待って確認、を繰り返す。
# 止められないときは例外にして、ファイルを入れ替えさせない。
function Test-AgentProcessRunning {
    return $null -ne (Get-Process -Name 'sagent' -ErrorAction SilentlyContinue)
}

function Stop-AgentProcess {
    param([int]$TimeoutSec = 15)
    # 1) タスクスケジューラのタスクを先に止める (自動再起動を防ぐ)
    $task = Get-ScheduledTask -TaskName 'sMCPHub-Agent' -ErrorAction SilentlyContinue
    if ($null -ne $task) {
        Stop-ScheduledTask -TaskName 'sMCPHub-Agent' -ErrorAction SilentlyContinue | Out-Null
    }
    if (-not (Test-AgentProcessRunning)) { return }
    # 2) まずは通常終了 (WM_CLOSE) を試す
    try { & taskkill.exe /IM 'sagent.exe' 2>$null | Out-Null } catch { }
    $graceDeadline = (Get-Date).AddSeconds([Math]::Max(2, [int]($TimeoutSec / 3)))
    while ((Get-Date) -lt $graceDeadline) {
        if (-not (Test-AgentProcessRunning)) { return }
        Start-Sleep -Milliseconds 250
    }
    # 3) 残っていれば強制終了を数回試す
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
        $msg = '管理者権限に昇格できませんでした (UAC をキャンセルしたか、許可されませんでした)。'
        Write-Host $msg
        if (-not $NoPause) {
            # スタートメニューのショートカットは -WindowStyle Hidden で起動するため、
            # ここで Read-Host をすると見えない窓で固まってしまう。ダイアログで知らせる。
            try {
                Add-Type -AssemblyName System.Windows.Forms -ErrorAction Stop
                [System.Windows.Forms.MessageBox]::Show($msg, 'sMCPHub Agent 更新', 'OK', 'Warning') | Out-Null
            } catch {
                Read-Host 'Enter キーで閉じます' | Out-Null
            }
        }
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

# ---- Ed25519 署名検証 (SHA256SUMS.txt.sig は 128 文字の hex、公開鍵は固定) ----
# Windows PowerShell 5.1 でも動くよう、.NET の BigInteger だけで実装する (外部ツール不要)。
# 公開鍵は internal/selfupdate/selfupdate.go の DefaultPubKey と同じ値をここに固定で持つ。
$script:ReleasePubKeyHex = '5b19f10b08534ffc9c626b76e1f9984077efb5ae5e5538cca20dfd44f8594354'
$script:Ed25519Ctx = $null

function ConvertFrom-HexString {
    param([string]$Hex)
    if ($null -eq $Hex) { return $null }
    $Hex = $Hex.Trim()
    if ($Hex -notmatch '^[0-9a-fA-F]+$' -or ($Hex.Length % 2) -ne 0) { return $null }
    $bytes = New-Object byte[] ($Hex.Length / 2)
    for ($i = 0; $i -lt $bytes.Length; $i++) {
        $bytes[$i] = [Convert]::ToByte($Hex.Substring($i * 2, 2), 16)
    }
    return ,$bytes
}

function Get-Ed25519Context {
    if ($null -ne $script:Ed25519Ctx) { return $script:Ed25519Ctx }
    $q = [System.Numerics.BigInteger]::Pow(2, 255) - 19
    $l = [System.Numerics.BigInteger]::Pow(2, 252) + [System.Numerics.BigInteger]::Parse('27742317777372353535851937790883648493')
    $d = [System.Numerics.BigInteger]::Parse('37095705934669439343138083508754565189542113879843219016388785533085940283555')
    $ii = [System.Numerics.BigInteger]::Parse('19681161376707505956807079304988542015446066515923890162744021073123829784752')
    $bx = [System.Numerics.BigInteger]::Parse('15112221349535400772501151409588531511454012693041857206046113283949847762202')
    $by = [System.Numerics.BigInteger]::Parse('46316835694926478169428394003475163141307993866256225615783033603165251855960')
    $script:Ed25519Ctx = @{ Q = $q; L = $l; D = $d; I = $ii; BX = $bx; BY = $by; E = [System.Numerics.BigInteger]::Divide($q + 3, 8); QMinus2 = $q - 2 }
    return $script:Ed25519Ctx
}

# Edwards 曲線 -x^2 + y^2 = 1 + d x^2 y^2 の点の加算 (アフィン座標、点は @(x, y))
function Invoke-EdPointAdd {
    param($P1, $P2, $Ctx)
    $mod = $Ctx.Q; $dd = $Ctx.D
    $x1 = $P1[0]; $y1 = $P1[1]; $x2 = $P2[0]; $y2 = $P2[1]
    $x1x2 = ($x1 * $x2) % $mod
    $y1y2 = ($y1 * $y2) % $mod
    $t = ((($dd * $x1x2) % $mod) * $y1y2) % $mod
    $numx = (($x1 * $y2) + ($y1 * $x2)) % $mod
    $numy = ($y1y2 + $x1x2) % $mod
    $denx = (1 + $t) % $mod
    $deny = ((1 - $t) % $mod + $mod) % $mod
    $x3 = ($numx * [System.Numerics.BigInteger]::ModPow($denx, $Ctx.QMinus2, $mod)) % $mod
    $y3 = ($numy * [System.Numerics.BigInteger]::ModPow($deny, $Ctx.QMinus2, $mod)) % $mod
    return @($x3, $y3)
}

function Invoke-EdScalarMult {
    param([System.Numerics.BigInteger]$Scalar, $P, $Ctx)
    $Q = @([System.Numerics.BigInteger]::Zero, [System.Numerics.BigInteger]::One)
    $N = $P
    $k = $Scalar
    while ($k -gt 0) {
        if (($k % 2) -ne 0) {
            $Q = Invoke-EdPointAdd $Q $N $Ctx
        }
        $N = Invoke-EdPointAdd $N $N $Ctx
        $k = $k / 2
    }
    return $Q
}

# 32 バイトの圧縮表現を点 @(x, y) に戻す。曲線上に無ければ $null
function ConvertTo-EdPoint {
    param([byte[]]$Bytes, $Ctx)
    if ($null -eq $Bytes -or $Bytes.Length -ne 32) { return $null }
    $q = $Ctx.Q
    $b = New-Object byte[] 32
    [Array]::Copy($Bytes, 0, $b, 0, 32)
    $sign = ($b[31] -band 0x80) -ne 0
    $b[31] = [byte]($b[31] -band 0x7F)
    $y = New-Object System.Numerics.BigInteger -ArgumentList (,$b)
    if ($y -lt 0 -or $y -ge $q) { return $null }
    $y2 = ($y * $y) % $q
    $num = ((($y2 - 1) % $q) + $q) % $q
    $den = (($Ctx.D * $y2 + 1) % $q + $q) % $q
    $xx = ($num * [System.Numerics.BigInteger]::ModPow($den, $Ctx.QMinus2, $q)) % $q
    $x = [System.Numerics.BigInteger]::ModPow($xx, $Ctx.E, $q)
    if ((((($x * $x - $xx) % $q) + $q) % $q) -ne 0) {
        $x = ($x * $Ctx.I) % $q
    }
    if ((((($x * $x - $xx) % $q) + $q) % $q) -ne 0) { return $null }
    if ((($x % 2) -ne 0) -ne $sign) { $x = $q - $x }
    if ($x -ge $q) { return $null }
    return @($x, $y)
}

# Ed25519 署名 (64 バイト) をメッセージと 64 文字 hex の公開鍵で検証する
function Test-Ed25519Signature {
    param([byte[]]$Message, [byte[]]$Signature, [string]$PublicKeyHex)
    if ($null -eq $Message -or $null -eq $Signature -or $Signature.Length -ne 64) { return $false }
    $pub = ConvertFrom-HexString $PublicKeyHex
    if ($null -eq $pub -or $pub.Length -ne 32) { return $false }
    $ctx = Get-Ed25519Context
    $l = $ctx.L
    $rb = New-Object byte[] 32
    $sb = New-Object byte[] 32
    [Array]::Copy($Signature, 0, $rb, 0, 32)
    [Array]::Copy($Signature, 32, $sb, 0, 32)
    $R = ConvertTo-EdPoint $rb $ctx
    if ($null -eq $R) { return $false }
    $A = ConvertTo-EdPoint $pub $ctx
    if ($null -eq $A) { return $false }
    $sb33 = New-Object byte[] 33
    [Array]::Copy($sb, 0, $sb33, 0, 32)
    $S = New-Object System.Numerics.BigInteger -ArgumentList (,$sb33)
    if ($S -lt 0 -or $S -ge $l) { return $false }
    $sha = [System.Security.Cryptography.SHA512]::Create()
    $ms = New-Object System.IO.MemoryStream
    $ms.Write($rb, 0, 32)
    $ms.Write($pub, 0, 32)
    $ms.Write($Message, 0, $Message.Length)
    $digest = $sha.ComputeHash($ms.ToArray())
    $ms.Dispose()
    $sha.Dispose()
    $kb = New-Object byte[] 65
    [Array]::Copy($digest, 0, $kb, 0, 64)
    $k = (New-Object System.Numerics.BigInteger -ArgumentList (,$kb)) % $l
    $lhs = Invoke-EdScalarMult $S @($ctx.BX, $ctx.BY) $ctx
    $kA = Invoke-EdScalarMult $k $A $ctx
    $rhs = Invoke-EdPointAdd $R $kA $ctx
    return ($lhs[0] -eq $rhs[0] -and $lhs[1] -eq $rhs[1])
}

# sagent.exe は GUI 版 (-H=windowsgui) なので、普通に & $Exe -version と書くと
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
        if ($vi -and $vi.FileVersion) { return ('sagent ' + $vi.FileVersion.Trim()) }
        if ($vi -and $vi.ProductVersion) { return ('sagent ' + $vi.ProductVersion.Trim()) }
    } catch {
    }
    return ''
}

# 同じフォルダに一時ファイルを作ってから入れ替える
# (フォルダの ACL・継承を引き継ぎ、ほぼ原子的に入れ替わる)
# ウイルス対策の一時的なロックなどに備えて数回リトライする。
function Install-Replace {
    param([string]$Src, [string]$Dst)
    $dir = Split-Path -Parent $Dst
    $leaf = Split-Path -Leaf $Dst
    $tmp = Join-Path $dir ('.' + $leaf + '.new')
    Copy-Item -Path $Src -Destination $tmp -Force
    if (Test-Path $Dst) {
        $lastErr = ''
        for ($i = 0; $i -lt 5; $i++) {
            try {
                [System.IO.File]::Replace($tmp, $Dst, $null)
                return
            } catch {
                $lastErr = $_.Exception.Message
                Start-Sleep -Milliseconds 400
            }
        }
        Remove-Item -Path $tmp -Force -ErrorAction SilentlyContinue
        throw ('ファイルを原子的に入れ替えできませんでした: ' + $Dst + ' (' + $lastErr + ')')
    }
    [System.IO.File]::Move($tmp, $Dst)
}

$exitCode = 0
try {
    $Dir = $PSScriptRoot
    $Exe = Join-Path $Dir 'sagent.exe'
    $Hubctl = Join-Path $Dir 'shubctl.exe'
    $VersionFile = Join-Path $Dir 'version.txt'
    $TaskName = 'sMCPHub-Agent'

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
        Write-Host "最新の Suzume リリースを確認しています: https://github.com/$Repo/releases"
        $headers = @{ 'User-Agent' = 'sagent-updater'; 'Accept' = 'application/vnd.github+json' }
        # Suzume チャンネル (v*-Suzume.*) は Pre-Release を含む Releases 一覧から選ぶ。
        # /releases/latest は Pre-Release を除外し、旧 mcphub の安定版を返すため使わない。
        $list = @(Invoke-RestMethod -Uri ('https://api.github.com/repos/' + $Repo + '/releases?per_page=30') -Headers $headers -UseBasicParsing)
        $rel = $list | Where-Object { (-not $_.draft) -and ([string]$_.tag_name -match 'Suzume') } | Select-Object -First 1
        if ($null -eq $rel) { throw 'Suzume リリース (v*-Suzume.*) が見つかりませんでした' }
        $target = [string]$rel.tag_name
        if ($target -eq '') { throw '最新リリースのタグを取得できませんでした' }
    }
    if (-not $target.StartsWith('v')) { $target = 'v' + $target }
    $targetVersion = $target.Substring(1)

    Write-Host ''
    Write-Host '== sMCPHub Agent の更新確認 =='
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
        throw ('sagent.exe がありません: ' + $Exe + ' (先に sagent-setup.exe でインストールしてください)')
    }

    $stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
    $rand = [guid]::NewGuid().ToString('N')
    $tmpDir = Join-Path $env:TEMP ('sagent-update-' + $stamp + '-' + $rand)
    New-Item -ItemType Directory -Force $tmpDir | Out-Null
    $base = 'https://github.com/' + $Repo + '/releases/download/' + $target
    $ProgressPreference = 'SilentlyContinue'
    Invoke-WebRequest -Uri ($base + '/SHA256SUMS.txt') -OutFile (Join-Path $tmpDir 'SHA256SUMS.txt') -UseBasicParsing -Headers @{ 'User-Agent' = 'sagent-updater' }
    try {
        Invoke-WebRequest -Uri ($base + '/SHA256SUMS.txt.sig') -OutFile (Join-Path $tmpDir 'SHA256SUMS.txt.sig') -UseBasicParsing -Headers @{ 'User-Agent' = 'sagent-updater' }
    } catch {
        throw ('署名ファイル SHA256SUMS.txt.sig を取得できませんでした (署名なしのため中止します): ' + $_.Exception.Message)
    }
    $sumsPath = Join-Path $tmpDir 'SHA256SUMS.txt'
    $sigPath = Join-Path $tmpDir 'SHA256SUMS.txt.sig'
    $sigText = ''
    if (Test-Path $sigPath) {
        $sigText = [string](Get-Content -Path $sigPath -Raw)
        $sigText = $sigText.Trim()
    }
    if ($sigText -notmatch '^[0-9a-fA-F]{128}$') {
        throw '署名ファイル SHA256SUMS.txt.sig の形式が不正です (改ざん・破損の可能性)。ダウンロードしたファイルは信用できないため中止しました。'
    }
    $sigBytes = ConvertFrom-HexString $sigText
    $sumsBytes = [System.IO.File]::ReadAllBytes($sumsPath)
    if (-not (Test-Ed25519Signature -Message $sumsBytes -Signature $sigBytes -PublicKeyHex $script:ReleasePubKeyHex)) {
        throw 'SHA256SUMS.txt の Ed25519 署名の検証に失敗しました (改ざん・破損の可能性)。ダウンロードしたファイルは信用できないため中止しました。'
    }
    Write-Host '[OK] SHA256SUMS.txt の Ed25519 署名を確認しました'
    Invoke-WebRequest -Uri ($base + '/sagent.exe') -OutFile (Join-Path $tmpDir 'sagent.exe') -UseBasicParsing -Headers @{ 'User-Agent' = 'sagent-updater' }
    $hasHubctl = Test-Path $Hubctl
    if ($hasHubctl) {
        Invoke-WebRequest -Uri ($base + '/shubctl.exe') -OutFile (Join-Path $tmpDir 'shubctl.exe') -UseBasicParsing -Headers @{ 'User-Agent' = 'sagent-updater' }
    }

    $files = @('sagent.exe')
    if ($hasHubctl) { $files += 'shubctl.exe' }
    foreach ($f in $files) {
        $exp = Get-ExpectedHash -SumsPath $sumsPath -Name $f
        if ($exp -eq '') { throw ('SHA256SUMS.txt に ' + $f + ' のハッシュがありません (ハッシュ一覧に無いファイルは検証できないため中止します)') }
        $act = (Get-FileHash -Path (Join-Path $tmpDir $f) -Algorithm SHA256).Hash.ToLower()
        if ($act -ne $exp) {
            throw ('SHA-256 が一致しません: ' + $f + ' (期待値 ' + $exp + ' / 実際 ' + $act + ')。ダウンロードしたファイルは信用できないため中止しました。')
        }
        Write-Host ('[OK] ' + $f + ' の SHA-256 を確認しました (' + $act + ')')
    }

    # タスクとプロセスを止める (終了を確認してから入れ替える)
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    Stop-AgentProcess

    # バックアップ (config.json / snp_state.json / token.dat には触れない)
    $backupDir = Join-Path $env:ProgramData ('sagent-backup\' + $stamp)
    New-Item -ItemType Directory -Force $backupDir | Out-Null
    Copy-Item -Path $Exe -Destination (Join-Path $backupDir 'sagent.exe') -Force
    if ($hasHubctl) {
        Copy-Item -Path $Hubctl -Destination (Join-Path $backupDir 'shubctl.exe') -Force
    }
    Write-Host ('今のバイナリをバックアップしました: ' + $backupDir)

    function Restore-Backup {
        try { Stop-AgentProcess } catch { Write-Host ('[注意] ' + $_.Exception.Message) }
        Install-Replace -Src (Join-Path $backupDir 'sagent.exe') -Dst $Exe
        if ($hasHubctl) {
            Install-Replace -Src (Join-Path $backupDir 'shubctl.exe') -Dst $Hubctl
        }
        if ($null -ne $task) {
            Start-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
        }
    }

    # 入れ替え (失敗時は必ずバックアップから戻す)
    try {
        Install-Replace -Src (Join-Path $tmpDir 'sagent.exe') -Dst $Exe
        if ($hasHubctl) {
            Install-Replace -Src (Join-Path $tmpDir 'shubctl.exe') -Dst $Hubctl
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
    if ($newVer -notmatch 'sagent') {
        Write-Host '[エラー] 新しい sagent.exe を起動できませんでした。前のバイナリに戻します...'
        Restore-Backup
        $exitCode = 1
    } else {
        # タスクを開始して、常駐しているか確かめる (端末が未登録なら常駐しないので確認しない)
        $paired = (Test-Path (Join-Path $Dir 'snp_state.json')) -or (Test-Path (Join-Path $Dir 'token.dat'))
        $started = $true
        if ($null -ne $task -and $paired) {
            Start-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
            $started = $false
            for ($i = 0; $i -lt 10; $i++) {
                Start-Sleep -Milliseconds 1000
                $procNow = Get-Process -Name 'sagent' -ErrorAction SilentlyContinue
                if ($null -ne $procNow) { $started = $true; break }
            }
        }
        if (-not $started) {
            Write-Host '[エラー] エージェントが起動しませんでした。前のバイナリに戻します...'
            Restore-Backup
            Start-Sleep -Seconds 2
            $procBack = Get-Process -Name 'sagent' -ErrorAction SilentlyContinue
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
            Write-Host '  config.json・snp_state.json・token.dat (端末の登録と設定) はそのまま残しています。'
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
