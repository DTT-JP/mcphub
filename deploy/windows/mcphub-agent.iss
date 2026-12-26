; MCP Hub Agent Inno Setup スクリプト (Inno Setup 6 以降 / 64bit)
;
; 事前準備:
;   1. dist\windows-amd64\mcphub-agent.exe を用意する
;   2. ISCC.exe mcphub-agent.iss を実行すると Output\mcphub-agent-setup.exe ができる
;      (install.ps1 と uninstall.ps1 を同じフォルダに置いてから実行すること)
;
; インストール内容:
;   - C:\Program Files\MCPHubAgent\mcphub-agent.exe (+ install.ps1 / uninstall.ps1)
;   - install.ps1 -SkipCopy を実行して ACL・タスクスケジューラ(最上位の特権)を登録
;   - アンインストール時に uninstall.ps1 -SkipExeRemoval -PurgeToken を実行

#define MyAppName "MCP Hub Agent"
#define MyAppVersion "1.0.0"
#define MyAppExeName "mcphub-agent.exe"

[Setup]
AppId={{7E8B3E37-5C55-4B0B-9C8E-2B5F5B1E6A11}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
DefaultDirName={autopf}\MCPHubAgent
DefaultGroupName={#MyAppName}
DisableProgramGroupPage=yes
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
PrivilegesRequired=admin
OutputBaseFilename=mcphub-agent-setup
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
UninstallDisplayName={#MyAppName}

[Languages]
Name: "japanese"; MessagesFile: "compiler:Languages\Japanese.isl"

[Files]
Source: "{#MyAppExeName}"; DestDir: "{app}"; Flags: ignoreversion
Source: "install.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "uninstall.ps1"; DestDir: "{app}"; Flags: ignoreversion

[Run]
Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\install.ps1"" -SkipCopy"; \
  StatusMsg: "常駐の設定とタスクスケジューラの登録をしています..."; \
  Flags: runhidden waituntilterminated

Filename: "{app}\{#MyAppExeName}"; Parameters: "-pair https://hub.example.com"; \
  Description: "今すぐ端末を登録する (HubのURLは後で書き換え)"; \
  Flags: postinstall shellexec skipifsilent unchecked

[UninstallRun]
Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\uninstall.ps1"" -SkipExeRemoval -PurgeToken"; \
  Flags: runhidden waituntilterminated; RunOnceId: "UninstallAgent"

[UninstallDelete]
Type: filesandordirs; Name: "{app}"
