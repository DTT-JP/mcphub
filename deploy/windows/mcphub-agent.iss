; MCP Hub Agent インストーラー (Inno Setup 6 以降 / 64bit Windows)
;
; 作られるもの: mcphub-agent-setup.exe
;   - 管理者権限 (UAC) で起動し、インストール先を選べる (既定: C:\Program Files\MCPHubAgent)
;   - Hub の URL とこの PC の名前を入力するページがある
;   - タスク: ログオン時に自動起動するタスクスケジューラ登録 / ACL を管理者と SYSTEM だけにする /
;             hubctl.exe (持ち主用 CLI) も一緒に入れる
;   - 最後に端末の登録 (mcphub-agent.exe -pair <URL>) を始められる。8文字のコードを hubctl で承認する
;   - スタートメニューに「MCP Hub Agent を更新」(update.ps1) のショートカットを作る
;   - アンインストールは「設定 > アプリ」(Programs and Features) から。トークンと設定を消すか聞く
;
; コンパイル:
;   ISCC.exe deploy\windows\mcphub-agent.iss
;   ISCC.exe /DAppVersion=0.1.1 /DBinDir=<dir> /DOutDir=<dir> deploy\windows\mcphub-agent.iss
;
; 必要なファイル (ISCC を実行するとき):
;   {#BinDir}\mcphub-agent.exe   … 必須
;   {#BinDir}\hubctl.exe         … 任意 (hubctl を選んだときだけ入る)
;   install.ps1 / uninstall.ps1 / pair.ps1 / update.ps1 … このスクリプトと同じフォルダ

#ifndef AppVersion
  #define AppVersion "0.1.1"
#endif
#ifndef OutDir
  #define OutDir "..\..\dist\installer"
#endif
#ifndef BinDir
  #if FileExists(AddBackslash(SourcePath) + "mcphub-agent.exe")
    #define BinDir AddBackslash(SourcePath)
  #elif FileExists(AddBackslash(SourcePath) + "..\..\dist\windows-amd64\mcphub-agent.exe")
    #define BinDir AddBackslash(SourcePath) + "..\..\dist\windows-amd64"
  #else
    #define BinDir "..\..\dist\windows-amd64"
  #endif
#endif

#define MyAppName "MCP Hub Agent"
#define MyAppExeName "mcphub-agent.exe"

[Setup]
AppId={{7E8B3E37-5C55-4B0B-9C8E-2B5F5B1E6A11}
AppName={#MyAppName}
AppVersion={#AppVersion}
AppVerName={#MyAppName} {#AppVersion}
AppPublisher=DTT-JP
DefaultDirName={autopf}\MCPHubAgent
DisableDirPage=no
DefaultGroupName={#MyAppName}
DisableProgramGroupPage=yes
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
PrivilegesRequired=admin
OutputDir={#OutDir}
OutputBaseFilename=mcphub-agent-setup
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
UninstallDisplayName={#MyAppName}
UninstallDisplayIcon={app}\{#MyAppExeName}

[Languages]
Name: "japanese"; MessagesFile: "compiler:Languages\Japanese.isl"

[Tasks]
Name: "regtask"; Description: "ログオン時に自動で起動するようタスクスケジューラに登録する (推奨)"; GroupDescription: "常駐の設定:"
Name: "hardacl"; Description: "インストール先とトークンを管理者と SYSTEM だけが読めるようにする (推奨)"; GroupDescription: "常駐の設定:"
Name: "hubctl"; Description: "持ち主用 CLI (hubctl.exe) も一緒にインストールする (管理者PC向け)"; GroupDescription: "追加のコンポーネント:"; Flags: unchecked

[Files]
Source: "{#BinDir}\mcphub-agent.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#BinDir}\hubctl.exe"; DestDir: "{app}"; Flags: ignoreversion; Tasks: hubctl
Source: "install.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "uninstall.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "pair.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "update.ps1"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{group}\MCP Hub Agent"; Filename: "{app}\{#MyAppExeName}"; Comment: "MCP Hub Agent"
Name: "{group}\MCP Hub Agent を更新"; Filename: "powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\update.ps1"""; WorkingDir: "{app}"; Comment: "MCP Hub Agent を最新リリースに更新します"
Name: "{group}\MCP Hub Agent をアンインストール"; Filename: "{uninstallexe}"

[Run]
Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\install.ps1"" -Dir ""{app}"" -SkipCopy{code:GetInstallFlags}"; \
  StatusMsg: "常駐の設定 (ACL・タスクスケジューラ) を登録しています..."; \
  Flags: runhidden waituntilterminated

Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\pair.ps1"" -HubUrl ""{code:GetHubUrl}"" -Name ""{code:GetDeviceName}"""; \
  Description: "端末の登録 (ペアリング) を今すぐ始める — 8文字のコードが表示されます"; \
  Flags: postinstall nowait runascurrentuser skipifsilent; \
  Check: ShouldPair

[UninstallRun]
Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\uninstall.ps1"" -Dir ""{app}"" -SkipExeRemoval"; \
  Flags: runhidden waituntilterminated; RunOnceId: "UninstallAgent"

[UninstallDelete]
Type: files; Name: "{app}\version.txt"

[Code]
var
  ConfigPage: TInputQueryWizardPage;
  DeleteSavedData: Boolean;

function IsValidHubUrl(S: String): Boolean;
var
  U: String;
begin
  U := Trim(S);
  Result := False;
  if (Length(U) > 8) and (CompareText(Copy(U, 1, 8), 'https://') = 0) then
  begin
    Result := True;
    Exit;
  end;
  if ((CompareText(Copy(U, 1, 16), 'http://127.0.0.1') = 0) and (Length(U) > 16)) or
     ((CompareText(Copy(U, 1, 16), 'http://localhost') = 0) and (Length(U) > 16)) then
    Result := True;
end;

function SanitizeDeviceName(S: String): String;
var
  I: Integer;
  C: Char;
begin
  Result := '';
  for I := 1 to Length(S) do
  begin
    C := S[I];
    if (C <> '"') and (C <> #13) and (C <> #10) then
      Result := Result + C;
  end;
  Result := Trim(Result);
end;

function GetHubUrl(Param: String): String;
var
  S: String;
begin
  S := Trim(ConfigPage.Values[0]);
  while (Length(S) > 1) and (S[Length(S)] = '/') do
    Delete(S, Length(S), 1);
  Result := S;
end;

function GetDeviceName(Param: String): String;
begin
  Result := SanitizeDeviceName(ConfigPage.Values[1]);
end;

function GetInstallFlags(Param: String): String;
begin
  Result := '';
  if not WizardIsTaskSelected('hardacl') then
    Result := Result + ' -NoAcl';
  if not WizardIsTaskSelected('regtask') then
    Result := Result + ' -NoTask';
end;

function ShouldPair: Boolean;
begin
  Result := (GetHubUrl('') <> '') and (not FileExists(ExpandConstant('{app}\token.dat')));
end;

procedure InitializeWizard;
begin
  DeleteSavedData := False;
  ConfigPage := CreateInputQueryPage(wpSelectTasks,
    'MCP Hub へ接続する設定',
    'Hub サーバーの URL と、この PC の名前を入力してください。',
    'Hub の公開 URL (https://...) と、PC 一覧に表示されるこの PC の名前です。' + #13#10 +
    'あとで変更するときは mcphub-agent.exe -pair をやり直してください。');
  ConfigPage.Add('Hub の URL (例: https://mcp.example.com):', False);
  ConfigPage.Add('この PC の名前 (空欄なら PC のホスト名):', False);
  ConfigPage.Values[0] := 'https://';
  ConfigPage.Values[1] := GetComputerNameString;
end;

function NextButtonClick(CurPageID: Integer): Boolean;
begin
  Result := True;
  if CurPageID = ConfigPage.ID then
  begin
    if not IsValidHubUrl(ConfigPage.Values[0]) then
    begin
      MsgBox('Hub の URL をもう一度確認してください。' + #13#10 + #13#10 +
             '・通常: https:// で始まる URL (例: https://mcp.example.com)' + #13#10 +
             '・テスト用: http://127.0.0.1 または http://localhost で始まる URL だけ可',
             mbError, MB_OK);
      Result := False;
    end;
  end;
end;

function IsSilentContext: Boolean;
begin
  { WizardSilent はセットアップ専用、UninstallSilent はアンインストーラー専用のため分ける }
  if IsUninstaller then
    Result := UninstallSilent
  else
    Result := WizardSilent;
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  { 入れた版を控える (update.ps1 が latest Release と比べるため) }
  if CurStep = ssPostInstall then
    SaveStringToFile(ExpandConstant('{app}\version.txt'), '{#AppVersion}' + #13#10, False);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  AppDir: String;
begin
  if CurUninstallStep = usUninstall then
  begin
    AppDir := ExpandConstant('{app}');
    if (not IsSilentContext) and
       (FileExists(AddBackslash(AppDir) + 'token.dat') or FileExists(AddBackslash(AppDir) + 'config.json')) then
    begin
      if MsgBox('保存されている端末トークン (token.dat) と設定 (config.json) も削除しますか?' + #13#10 + #13#10 +
                '「いいえ」を選ぶと残ります (あとで入れ直すとそのまま使えます)。',
                mbConfirmation, MB_YESNO or MB_DEFBUTTON2) = IDYES then
        DeleteSavedData := True;
    end;
  end
  else if CurUninstallStep = usPostUninstall then
  begin
    if DeleteSavedData then
    begin
      AppDir := ExpandConstant('{app}');
      DeleteFile(AddBackslash(AppDir) + 'token.dat');
      DeleteFile(AddBackslash(AppDir) + 'config.json');
      DeleteFile(AddBackslash(AppDir) + 'agent.log');
      RemoveDir(AppDir);
    end;
  end;
end;
