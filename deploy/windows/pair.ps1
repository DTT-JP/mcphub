# MCP Hub Agent ペアリング補助 (インストーラーの最後から起動される)
#
#   .\pair.ps1 -HubUrl https://mcp.example.com [-Name このPCの名前]
#
# 1. 端末を登録する (mcphub-agent.exe -pair <URL>)
#    画面に 8 文字のコードが出るので、持ち主が hubctl で承認する:
#      hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}'
# 2. 承認されて登録できたら、タスクスケジューラの MCPHubAgent を起動する

param(
    [Parameter(Mandatory = $true)][string]$HubUrl,
    [string]$Name = ''
)

$ErrorActionPreference = 'Stop'

# Go 製のエージェントは UTF-8 で出力するため、コンソールの文字化けを防ぐ
try {
    cmd /c chcp 65001 | Out-Null
    [Console]::OutputEncoding = [System.Text.Encoding]::UTF8
    [Console]::InputEncoding = [System.Text.Encoding]::UTF8
} catch {
}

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
& $Exe @AgentArgs
$Code = $LASTEXITCODE

Write-Host ''
if ($Code -eq 0 -and (Test-Path (Join-Path $Dir 'token.dat'))) {
    try {
        Start-ScheduledTask -TaskName 'MCPHubAgent' -ErrorAction SilentlyContinue
    } catch {
    }
    Write-Host '登録できました。エージェントを起動しました(通知領域のアイコンを右クリックで停止/終了)。'
    Start-Sleep -Seconds 4
} else {
    Write-Host '登録はまだ完了していません(コードの承認待ちのまま時間切れなど)。'
    Write-Host 'もう一度、管理者 PowerShell で次を実行してください:'
    Write-Host "  & `"$Exe`" -pair $HubUrl"
    Read-Host 'Enter キーで閉じます'
}
