# sMCPHub Agent ペアリング補助 (インストーラーの最後から起動される / 手動でも実行できる)
#
#   .\spair.ps1 -HubUrl https://mcp.example.com [-Name このPCの名前]
#
# 1. 端末を登録する (sagent.exe -pair <URL>)
#    ネイティブのペアリング画面に pairing_id と 8 文字の確認コード (XXXX-XXXX) が
#    大きく表示されるので、持ち主が承認する:
#      shubctl snp approve <pairing_id> <確認コード>
# 2. 承認されて登録できたら、常駐を開始する (タスクスケジューラの sMCPHub-Agent)

param(
    [Parameter(Mandatory = $true)][string]$HubUrl,
    [string]$Name = ''
)

$ErrorActionPreference = 'Stop'

$Dir = $PSScriptRoot
$Exe = Join-Path $Dir 'sagent.exe'
if (-not (Test-Path $Exe)) {
    Write-Host "sagent.exe が見つかりません: $Exe"
    Read-Host 'Enter キーで閉じます'
    exit 1
}

Write-Host '端末を sMCPHub に登録します...'
Write-Host "Hub の URL: $HubUrl"
Write-Host ''

$AgentArgs = @('-pair', $HubUrl, '-dir', $Dir)
if ($Name -ne '') {
    $AgentArgs += @('-name', $Name)
}

# sagent.exe は GUI 版 (-H=windowsgui) なので、ペアリング画面が開き終わるのを待つ
$proc = Start-Process -FilePath $Exe -ArgumentList $AgentArgs -Wait -PassThru
$Code = $proc.ExitCode

Write-Host ''
if ($Code -eq 0 -and ((Test-Path (Join-Path $Dir 'snp_state.json')) -or (Test-Path (Join-Path $Dir 'token.dat')))) {
    try {
        Start-ScheduledTask -TaskName 'sMCPHub-Agent' -ErrorAction SilentlyContinue
    } catch {
    }
    Write-Host '登録できました。エージェントを起動しました(通知領域のアイコンをクリックすると状態を表示します)。'
    Start-Sleep -Seconds 2
} else {
    Write-Host '登録はまだ完了していません(コードの承認待ちのままキャンセル・時間切れなど)。'
    Write-Host 'もう一度、管理者 PowerShell で次を実行してください:'
    Write-Host "  & `"$Exe`" -pair $HubUrl"
    Read-Host 'Enter キーで閉じます'
}
