; sMCPHub Agent インストーラー (Inno Setup 6 以降 / 64bit Windows)
;
; 作られるもの: sagent-setup.exe
;   - 管理者権限 (UAC) で起動し、インストール先を選べる (既定: C:\Program Files\sMCPHub)
;   - Hub の URL とこの PC の名前を入力するページがある
;   - タスク: ログオン時に自動起動するタスクスケジューラ登録 / ACL を管理者と SYSTEM だけにする /
;             shubctl.exe (持ち主用 CLI) も一緒に入れる
;   - 最後に端末の登録 (sagent.exe -pair <URL>) を始められる。8文字のコードを shubctl で承認する
;   - スタートメニューに「sMCPHub Agent を更新」(supdate.ps1) のショートカットを作る
;   - アンインストールは「設定 > アプリ」(Programs and Features) から。トークンと設定を消すか聞く
;   - すでにインストール済みの PC で開いたときは、最初にメンテナンス画面が出る:
;       更新 / 修復 (おすすめ) … 既存のインストール先でプログラムだけ入れ替え、
;                                  config.json・snp_state.json・token.dat・ACL はそのまま残し、タスクを再起動する (再ペアリングなし)
;       設定を変更 (再構成 / 再ペアリング) … Hub の URL・PC名・タスク・ACL・shubctl を変更 (終了画面で再ペアリング可)
;       アンインストール … 既存のアンインストーラーを起動し、何も変更せずセットアップを終える
;
; コンパイル:
;   ISCC.exe deploy\windows\sagent.iss
;   ISCC.exe /DAppVersion=0.3.0-Suzume.5 /DBinDir=<dir> /DOutDir=<dir> deploy\windows\sagent.iss
;
; 必要なファイル (ISCC を実行するとき):
;   {#BinDir}\sagent.exe   … 必須
;   {#BinDir}\shubctl.exe         … 任意 (shubctl を選んだときだけ入る)
;   sinstall.ps1 / suninstall.ps1 / spair.ps1 / supdate.ps1 … このスクリプトと同じフォルダ

#ifndef AppVersion
  #define AppVersion "0.3.0-Suzume.5"
#endif
#ifndef OutDir
  #define OutDir "..\..\dist\installer"
#endif
#ifndef BinDir
  #if FileExists(AddBackslash(SourcePath) + "sagent.exe")
    #define BinDir AddBackslash(SourcePath)
  #elif FileExists(AddBackslash(SourcePath) + "..\..\dist\windows-amd64\sagent.exe")
    #define BinDir AddBackslash(SourcePath) + "..\..\dist\windows-amd64"
  #else
    #define BinDir "..\..\dist\windows-amd64"
  #endif
#endif

#define MyAppName "sMCPHub Agent (Suzume)"
#define MyAppExeName "sagent.exe"

[Setup]
AppId={{C4F2A9D1-7B6E-4E2B-9D3A-51F0B7C2E9A4}
AppName={#MyAppName}
AppVersion={#AppVersion}
AppVerName={#MyAppName} {#AppVersion}
AppPublisher=DTT-JP
DefaultDirName={autopf}\sMCPHub
DisableDirPage=no
DefaultGroupName={#MyAppName}
DisableProgramGroupPage=yes
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
PrivilegesRequired=admin
OutputDir={#OutDir}
OutputBaseFilename=sagent-setup
SetupIconFile=icons\sagent-online.ico
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
UninstallDisplayName={#MyAppName}
UninstallDisplayIcon={app}\{#MyAppExeName}
UsePreviousTasks=yes
; 稼働中の sagent.exe は Inno Setup 既定の Restart Manager に任せない。
; トレイ常駐のエージェントは昔 WM_CLOSE で終了しなかったり、状態ウィンドウが隠れるだけだったため、
; 「使用中」ダイアログやコピー失敗（壊れたインストール）になっていた (#65)。
; 代わりに PrepareToInstall で タスク停止 → taskkill /F /T → 終了確認 を行い、
; 止められないときはファイルを一切触らずに中止する。
CloseApplications=no
RestartApplications=no

[Languages]
Name: "japanese"; MessagesFile: "compiler:Languages\Japanese.isl"

[Tasks]
Name: "regtask"; Description: "ログオン時に自動で起動するようタスクスケジューラに登録する (推奨)"; GroupDescription: "常駐の設定:"
Name: "hardacl"; Description: "インストール先とトークンを管理者と SYSTEM だけが読めるようにする (推奨)"; GroupDescription: "常駐の設定:"
Name: "shubctl"; Description: "持ち主用 CLI (shubctl.exe) も一緒にインストールする (管理者PC向け)"; GroupDescription: "追加のコンポーネント:"; Flags: unchecked

[Files]
Source: "{#BinDir}\sagent.exe"; DestDir: "{app}"; Flags: ignoreversion; BeforeInstall: StopAgent
Source: "{#BinDir}\shubctl.exe"; DestDir: "{app}"; Flags: ignoreversion; Tasks: shubctl
Source: "{#BinDir}\shubctl.exe"; DestDir: "{app}"; Flags: ignoreversion; Check: KeepExistingHubctl
Source: "sinstall.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "suninstall.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "spair.ps1"; DestDir: "{app}"; Flags: ignoreversion
Source: "supdate.ps1"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{group}\sMCPHub Agent"; Filename: "{app}\{#MyAppExeName}"; Comment: "sMCPHub Agent"
Name: "{group}\sMCPHub Agent を更新"; Filename: "powershell.exe"; Parameters: "-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File ""{app}\supdate.ps1"""; WorkingDir: "{app}"; Comment: "sMCPHub Agent を最新リリースに更新します"
Name: "{group}\sMCPHub Agent をアンインストール"; Filename: "{uninstallexe}"

[Run]
; sinstall.ps1 (postinstall なし) は Setup と同じ管理者の資格情報で実行される。
; 一方、postinstall 付きの Run 行は Inno Setup の仕様で既定が runasoriginaluser
; (Setup を起動した元の非昇格ユーザー) になる。hardacl タスクはインストール先を
; 「管理者と SYSTEM だけ」に絞るので、非昇格のままだと sagent.exe を起動できず
; Windows のエラーコード 5 (ERROR_ACCESS_DENIED) になる。
; ペアリング画面も config.json / token.dat をインストール先に書くため管理者権限が必要。
; そのため runascurrentuser を付けて、Setup (管理者) と同じ資格情報で起動する。
Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\sinstall.ps1"" -Dir ""{app}"" -SkipCopy{code:GetInstallFlags}"; \
  StatusMsg: "常駐の設定 (ACL・タスクスケジューラ) を登録しています..."; \
  Flags: runhidden waituntilterminated

Filename: "{app}\{#MyAppExeName}"; \
  Parameters: "-pair ""{code:GetHubUrl}"" -name ""{code:GetDeviceName}"" -dir ""{app}"""; \
  Description: "端末の登録 (ペアリング) を今すぐ始める — 承認用のコードが画面に表示されます"; \
  Flags: postinstall nowait skipifsilent runascurrentuser; \
  Check: ShouldPair

[UninstallRun]
Filename: "powershell.exe"; \
  Parameters: "-NoProfile -ExecutionPolicy Bypass -File ""{app}\suninstall.ps1"" -Dir ""{app}"" -SkipExeRemoval"; \
  Flags: runhidden waituntilterminated; RunOnceId: "UninstallAgent"

[UninstallDelete]
Type: files; Name: "{app}\version.txt"

[Code]
const
  UninstallRegPath = 'Software\Microsoft\Windows\CurrentVersion\Uninstall\{C4F2A9D1-7B6E-4E2B-9D3A-51F0B7C2E9A4}_is1';

var
  MaintPage: TInputOptionWizardPage;
  ConfigPage: TInputQueryWizardPage;
  DeleteSavedData: Boolean;
  AlreadyInstalled: Boolean;
  ExistingDir: String;
  ExistingHubUrl: String;
  MaintenanceMode: Integer; // 0=更新/修復, 1=設定を変更(再構成)
  CancelWithoutPrompt: Boolean;

function IsValidHubUrl(S: String): Boolean;
var
  U, Host: String;
  I: Integer;
begin
  U := Trim(S);
  Result := False;
  if (Length(U) > 8) and (CompareText(Copy(U, 1, 8), 'https://') = 0) then
  begin
    Result := True;
    Exit;
  end;
  if CompareText(Copy(U, 1, 7), 'http://') <> 0 then
    Exit;
  U := Copy(U, 8, Length(U));
  if Length(U) = 0 then
    Exit;
  { [::1] は : を含むので先に完全一致で調べる }
  if CompareText(Copy(U, 1, 5), '[::1]') = 0 then
  begin
    if (Length(U) = 5) or (U[6] = '/') or (U[6] = ':') then
      Result := True;
    Exit;
  end;
  { ホスト部分は最初の / または : まで。127.0.0.1.evil.com や localhostX は通さない }
  I := 1;
  while (I <= Length(U)) and (U[I] <> '/') and (U[I] <> ':') do
    Inc(I);
  Host := LowerCase(Copy(U, 1, I - 1));
  if (Host <> '127.0.0.1') and (Host <> 'localhost') then
    Exit;
  if I > Length(U) then
    Result := True
  else
    Result := (U[I] = '/') or (U[I] = ':');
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

function RegKeyExistsAny(const SubKey: String): Boolean;
begin
  Result := False;
  if RegKeyExists(HKLM64, SubKey) then
    Result := True
  else if RegKeyExists(HKLM32, SubKey) then
    Result := True
  else if RegKeyExists(HKLM, SubKey) then
    Result := True;
end;

function ReadUninstallString(const ValueName: String): String;
var
  S: String;
begin
  S := '';
  if not RegQueryStringValue(HKLM64, UninstallRegPath, ValueName, S) then
    if not RegQueryStringValue(HKLM32, UninstallRegPath, ValueName, S) then
      RegQueryStringValue(HKLM, UninstallRegPath, ValueName, S);
  Result := S;
end;

{ 導入済みかを Uninstall レジストリキー (InstallLocation) と
  version.txt + sagent.exe の痕跡で判定する }
function DetectExistingInstall: Boolean;
var
  Dir: String;
begin
  Result := False;
  Dir := Trim(ReadUninstallString('InstallLocation'));
  if Dir = '' then
    Dir := ExpandConstant('{commonpf}\sMCPHub');
  if RegKeyExistsAny(UninstallRegPath) then
    Result := True
  else if FileExists(AddBackslash(Dir) + 'version.txt') and FileExists(AddBackslash(Dir) + 'sagent.exe') then
    Result := True;
  if Result then
    ExistingDir := Dir;
end;

{ config.json の "url" (https://...) から Hub の URL を読む }
function ExtractJsonString(const Json, Key: String): String;
var
  P, Q: Integer;
  Pattern: String;
begin
  Result := '';
  Pattern := '"' + Key + '"';
  P := Pos(Pattern, Json);
  if P = 0 then
    Exit;
  P := P + Length(Pattern);
  while (P <= Length(Json)) and (Json[P] <> ':') do
    Inc(P);
  Inc(P);
  while (P <= Length(Json)) and ((Json[P] = ' ') or (Json[P] = #9) or (Json[P] = #13) or (Json[P] = #10)) do
    Inc(P);
  if (P > Length(Json)) or (Json[P] <> '"') then
    Exit;
  Inc(P);
  Q := P;
  while (Q <= Length(Json)) and (Json[Q] <> '"') do
    Inc(Q);
  Result := Copy(Json, P, Q - P);
end;

function ReadExistingHubUrl(const Dir: String): String;
var
  Path, Content: String;
  Raw: AnsiString;
begin
  Result := '';
  Path := AddBackslash(Dir) + 'config.json';
  if not FileExists(Path) then
    Exit;
  if LoadStringFromFile(Path, Raw) then
  begin
    Content := Raw;
    Result := ExtractJsonString(Content, 'url');
  end;
end;

function GetUninstallerExe: String;
var
  S: String;
  P: Integer;
begin
  S := Trim(ReadUninstallString('UninstallString'));
  if (Length(S) > 0) and (S[1] = '"') then
  begin
    Delete(S, 1, 1);
    P := Pos('"', S);
    if P > 0 then
      S := Copy(S, 1, P - 1);
  end
  else if Length(S) > 0 then
  begin
    P := Pos('.exe', LowerCase(S));
    if P > 0 then
      S := Copy(S, 1, P + 3);
  end;
  if (S = '') or (not FileExists(S)) then
    S := AddBackslash(ExistingDir) + 'unins000.exe';
  if not FileExists(S) then
    S := ExpandConstant('{uninstallexe}');
  if not FileExists(S) then
    S := '';
  Result := S;
end;

{ メンテナンス画面で「更新 / 設定変更」を選んだときに、既存の値を画面に入れる }
procedure ApplyMaintenancePrefill;
begin
  if ExistingDir <> '' then
    WizardForm.DirEdit.Text := ExistingDir;
  if ExistingHubUrl <> '' then
    ConfigPage.Values[0] := ExistingHubUrl;
end;

{ [Files] の shubctl.exe 用: 更新/修復で、すでに shubctl.exe が入っているときだけ一緒に更新する }
function KeepExistingHubctl: Boolean;
begin
  Result := AlreadyInstalled and (MaintenanceMode = 0) and
            FileExists(AddBackslash(ExpandConstant('{app}')) + 'shubctl.exe');
end;

{ 常駐プロセス sagent.exe が動いているか (tasklist + find の終了コードで判定) }
function AgentProcessRunning: Boolean;
var
  ResultCode: Integer;
begin
  Result := Exec(ExpandConstant('{sys}\cmd.exe'),
    '/C tasklist /FI "IMAGENAME eq sagent.exe" /NH 2>NUL | find /I "sagent.exe" >NUL',
    '', SW_HIDE, ewWaitUntilTerminated, ResultCode) and (ResultCode = 0);
end;

{ 常駐タスクと sagent.exe を確実に止める。
  1) タスクを終了 (自動再起動を防ぐため先に止める)
  2) 通常終了 (WM_CLOSE) を試す
  3) 残っていれば taskkill /F /T で強制終了
  4) プロセスが消えるまで待って確認する }
function StopAgentProcess: Boolean;
var
  I, J, ResultCode: Integer;
begin
  Result := False;
  Exec(ExpandConstant('{sys}\schtasks.exe'), '/End /TN "sMCPHub-Agent"', '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
  if not AgentProcessRunning then
  begin
    Result := True;
    Exit;
  end;
  Exec(ExpandConstant('{sys}\taskkill.exe'), '/IM "sagent.exe"', '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
  for I := 1 to 8 do
  begin
    Sleep(250);
    if not AgentProcessRunning then
    begin
      Result := True;
      Exit;
    end;
  end;
  for J := 1 to 3 do
  begin
    Exec(ExpandConstant('{sys}\taskkill.exe'), '/F /T /IM "sagent.exe"', '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
    for I := 1 to 10 do
    begin
      Sleep(500);
      if not AgentProcessRunning then
      begin
        Result := True;
        Exit;
      end;
    end;
  end;
  Result := not AgentProcessRunning;
end;

{ [Files] の sagent.exe を置き換える直前に、常駐タスクとプロセスを止める }
procedure StopAgent;
begin
  if not AlreadyInstalled then
    Exit; { 新規インストールでは止めるものがない }
  StopAgentProcess;
end;

{ ファイルを触る前に、常駐プロセスを止められなければ何も変更せず中止する (#65) }
function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  Result := '';
  if not AlreadyInstalled then
    Exit;
  if not StopAgentProcess then
    Result := '常駐している sagent.exe を停止できませんでした。' + #13#10 +
              'タスク マネージャーで sagent.exe を終了するか、タスク スケジューラの「sMCPHub」を停止してから、' + #13#10 +
              'もう一度セットアップを実行してください (インストール済みのファイルは変更していません)。';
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
  if AlreadyInstalled and (MaintenanceMode = 1) then
    Result := Result + ' -NoStart';
end;

function ShouldPair: Boolean;
begin
  { 更新 / 修復: 再ペアリングしない (config.json と snp_state.json / token.dat をそのまま使う) }
  if AlreadyInstalled and (MaintenanceMode = 0) then
  begin
    Result := False;
    Exit;
  end;
  { 設定を変更: Hub の URL が入っていれば「端末の登録を今すぐ始める」を出す (終了画面で外せる) }
  if AlreadyInstalled and (MaintenanceMode = 1) then
  begin
    Result := GetHubUrl('') <> '';
    Exit;
  end;
  Result := (GetHubUrl('') <> '') and
            (not FileExists(ExpandConstant('{app}\snp_state.json'))) and
            (not FileExists(ExpandConstant('{app}\token.dat')));
end;

{ メンテナンス画面で選んだ内容に応じて、ページの表示・非表示を決める }
function ShouldSkipPage(PageID: Integer): Boolean;
begin
  Result := False;
  { 更新 / 修復では Hub の URL を変えない（変えるなら「設定を変更」を選んでもらう） }
  if (PageID = ConfigPage.ID) and AlreadyInstalled and (MaintenanceMode = 0) then
    Result := True;
end;

procedure InitializeWizard;
begin
  DeleteSavedData := False;
  MaintenanceMode := 0;
  CancelWithoutPrompt := False;
  AlreadyInstalled := DetectExistingInstall;
  ExistingHubUrl := '';
  MaintPage := nil;
  ConfigPage := CreateInputQueryPage(wpSelectTasks,
    'sMCPHub へ接続する設定',
    'Hub サーバーの URL と、この PC の名前を入力してください。',
    'Hub の公開 URL (https://...) と、PC 一覧に表示されるこの PC の名前です。' + #13#10 +
    'あとで変更するときは sagent.exe -pair をやり直してください。');
  ConfigPage.Add('Hub の URL (例: https://mcp.example.com):', False);
  ConfigPage.Add('この PC の名前 (空欄なら PC のホスト名):', False);
  ConfigPage.Values[0] := 'https://';
  ConfigPage.Values[1] := GetComputerNameString;

  if AlreadyInstalled then
  begin
    ExistingHubUrl := ReadExistingHubUrl(ExistingDir);
    { すでに入っているときは、最初に「更新 / 設定変更 / アンインストール」を選んでもらう }
    MaintPage := CreateInputOptionPage(wpWelcome,
      'sMCPHub Agent はすでにインストールされています',
      '行う操作を選んでください。',
      '「更新 / 修復」は config.json・snp_state.json・token.dat・ACL をそのまま残してプログラムだけを入れ替え、' +
      'タスクを再起動します（再ペアリングは行いません）。',
      True, False);
    MaintPage.Add('更新 / 修復（おすすめ） — プログラムを入れ替えて、設定・トークン・ACL はそのまま残す');
    MaintPage.Add('設定を変更（再構成 / 再ペアリング） — Hub の URL・PC名・タスク・ACL・shubctl を変更する');
    MaintPage.Add('アンインストール — sMCPHub Agent をこの PC から削除する');
    MaintPage.Values[0] := True;
  end;
end;

function NextButtonClick(CurPageID: Integer): Boolean;
var
  UninstExe: String;
  ErrCode: Integer;
begin
  Result := True;
  if (MaintPage <> nil) and (CurPageID = MaintPage.ID) then
  begin
    if MaintPage.Values[2] then
    begin
      { アンインストール: 既存のアンインストーラーを起動して、何も変更せずセットアップを終える }
      if MsgBox('sMCPHub Agent をアンインストールしますか?' + #13#10 + #13#10 +
                'アンインストーラーが起動します（トークンと設定を残すか消すかは、そこで選べます）。',
                mbConfirmation, MB_YESNO or MB_DEFBUTTON2) = IDYES then
      begin
        UninstExe := GetUninstallerExe;
        if UninstExe = '' then
        begin
          MsgBox('アンインストーラーが見つかりませんでした。Windows の「設定 > アプリ」から削除してください。', mbError, MB_OK);
          Result := False;
          Exit;
        end;
        if not Exec(UninstExe, '', '', SW_SHOWNORMAL, ewNoWait, ErrCode) then
        begin
          MsgBox('アンインストーラーを起動できませんでした (コード ' + IntToStr(ErrCode) + ')。', mbError, MB_OK);
          Result := False;
          Exit;
        end;
        CancelWithoutPrompt := True;
        Result := False;
        WizardForm.Close;
        Exit;
      end;
      Result := False;
      Exit;
    end;
    if MaintPage.Values[1] then
      MaintenanceMode := 1
    else
      MaintenanceMode := 0;
    ApplyMaintenancePrefill;
    Exit;
  end;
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

{ アンインストールを選んだときは「終了しますか?」の確認を出さずにセットアップを閉じる }
procedure CancelButtonClick(CurPageID: Integer; var Cancel, Confirm: Boolean);
begin
  if CancelWithoutPrompt then
    Confirm := False;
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
  { 入れた版を控える (supdate.ps1 が latest Release と比べるため) }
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
       (FileExists(AddBackslash(AppDir) + 'snp_state.json') or FileExists(AddBackslash(AppDir) + 'token.dat') or FileExists(AddBackslash(AppDir) + 'config.json')) then
    begin
      if MsgBox('保存されている端末の登録情報 (snp_state.json / token.dat) と設定 (config.json) も削除しますか?' + #13#10 + #13#10 +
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
      DeleteFile(AddBackslash(AppDir) + 'snp_state.json');
      DeleteFile(AddBackslash(AppDir) + 'token.dat');
      DeleteFile(AddBackslash(AppDir) + 'config.json');
      DeleteFile(AddBackslash(AppDir) + 'agent.log');
      RemoveDir(AppDir);
    end;
  end;
end;
