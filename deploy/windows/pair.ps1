# MCP Hub Agent ペアリング補助 (インストーラーの最後から起動される / 手動でも実行できる)
#
#   .\pair.ps1 -HubUrl https://mcp.example.com [-Name このPCの名前]
#
# 1. 端末を登録する (mcphub-agent.exe -pair <URL>)
#    ネイティブのペアリング画面に 8 文字のコードが大きく表示されるので、
#    持ち主が承認する:
#      hubctl approve <コード>
# 2. 承認されて登録できたら、常駐を開始する (タスクスケジューラの MCPHubAgent)

param(
    [Parameter(Mandatory = $true)][string]$HubUrl,
    [string]$Name = ''
)

$ErrorActionPreference = 'Stop'

$Dir = $PSScriptRoot
$Exe = Join-Path $Dir 'mcphub-agent.exe'
if (-not (Test-Path $Exe)) {
    Write-Host "mcphub-agent.exe が見つかりません: $Exe"
    Read-Host 'Enter キーで閉じます'
    exit 1
}

Write-Host '端末を MCP Hub に登録します...'
Write-Host "Hub の URL: $HubUrl"
Write-Host ''

$AgentArgs = @('-pair', $HubUrl, '-dir', $Dir)
if ($Name -ne '') {
    $AgentArgs += @('-name', $Name)
}

# mcphub-agent.exe は GUI 版 (-H=windowsgui) なので、ペアリング画面が開き終わるのを待つ
$proc = Start-Process -FilePath $Exe -ArgumentList $AgentArgs -Wait -PassThru
$Code = $proc.ExitCode

Write-Host ''
if ($Code -eq 0 -and (Test-Path (Join-Path $Dir 'token.dat'))) {
    try {
        Start-ScheduledTask -TaskName 'MCPHubAgent' -ErrorAction SilentlyContinue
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
