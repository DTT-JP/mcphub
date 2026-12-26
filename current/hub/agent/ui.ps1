$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes, System.Windows.Forms, System.Drawing
Add-Type -Name W -Namespace N -MemberDefinition '[DllImport("user32.dll")] public static extern bool SetProcessDPIAware(); [DllImport("user32.dll")] public static extern bool SetCursorPos(int x,int y); [DllImport("user32.dll")] public static extern void mouse_event(uint f,uint x,uint y,uint d,System.UIntPtr e);'
[void][N.W]::SetProcessDPIAware()
$in = $env:HUB_ARGS | ConvertFrom-Json
$a = $in.args
$AE = [System.Windows.Automation.AutomationElement]
$walk = [System.Windows.Automation.TreeWalker]::ControlViewWalker
$script:count = 0

function Click($x, $y) { [void][N.W]::SetCursorPos($x, $y); [N.W]::mouse_event(2,0,0,0,[UIntPtr]::Zero); [N.W]::mouse_event(4,0,0,0,[UIntPtr]::Zero) }
function Show($e, $hwnd, $level, $max) {
  if ($script:count -ge 300) { return }
  $c = $e.Current
  $type = $c.ControlType.ProgrammaticName -replace 'ControlType\.', ''
  if (-not $a.query -or "$($c.Name) $($c.AutomationId) $type" -like "*$($a.query)*") {
    $script:count++
    "{0}{1} '{2}' auto={3} id={4}:{5}" -f ('  ' * $level), $type, $c.Name, $c.AutomationId, $hwnd, ($e.GetRuntimeId() -join '.')
  }
  if ($level -lt $max) {
    $k = $walk.GetFirstChild($e)
    while ($k) { Show $k $hwnd ($level + 1) $max; $k = $walk.GetNextSibling($k) }
  }
}
function Find($id) {
  $hwnd, $rid = $id -split ':'
  $root = $AE::FromHandle([IntPtr][long]$hwnd)
  $cond = New-Object System.Windows.Automation.PropertyCondition($AE::RuntimeIdProperty, [int[]]($rid -split '\.'))
  $e = $root.FindFirst([System.Windows.Automation.TreeScope]::Subtree, $cond)
  if (-not $e) { throw 'element not found. run ui_tree again' }
  $e
}
function Pattern($e, $p) { $o = $null; if ($e.TryGetCurrentPattern($p::Pattern, [ref]$o)) { $o } }

switch ($in.tool) {
  'ui_windows' {
    $k = $walk.GetFirstChild($AE::RootElement)
    while ($k) { "{0} '{1}' pid={2}" -f $k.Current.NativeWindowHandle, $k.Current.Name, $k.Current.ProcessId; $k = $walk.GetNextSibling($k) }
  }
  'ui_tree' {
    $depth = if ($a.depth) { $a.depth } else { 4 }
    Show ($AE::FromHandle([IntPtr][long]$a.window)) $a.window 0 $depth
  }
  'ui_click' {
    if (-not $a.id) { Click $a.x $a.y; 'clicked'; break }
    $e = Find $a.id
    if ($p = Pattern $e ([System.Windows.Automation.InvokePattern])) { $p.Invoke() }
    elseif ($p = Pattern $e ([System.Windows.Automation.TogglePattern])) { $p.Toggle() }
    elseif ($p = Pattern $e ([System.Windows.Automation.SelectionItemPattern])) { $p.Select() }
    else { $pt = $e.GetClickablePoint(); Click ([int]$pt.X) ([int]$pt.Y) }
    'clicked'
  }
  'ui_set_text' {
    $e = Find $a.id
    if ($p = Pattern $e ([System.Windows.Automation.ValuePattern])) { $p.SetValue($a.text) }
    else { $e.SetFocus(); [Windows.Forms.SendKeys]::SendWait('^a'); [Windows.Forms.SendKeys]::SendWait(($a.text -replace '([+^%~(){}\[\]])', '{$1}')) }
    'set'
  }
  'ui_keys' { [Windows.Forms.SendKeys]::SendWait($a.keys); 'sent' }
  'screenshot' {
    $r = [Windows.Forms.SystemInformation]::VirtualScreen
    $full = New-Object Drawing.Bitmap($r.Width, $r.Height)
    [Drawing.Graphics]::FromImage($full).CopyFromScreen($r.Location, [Drawing.Point]::Empty, $r.Size)
    $s = [Math]::Min(1.0, 1600 / $r.Width)
    $small = New-Object Drawing.Bitmap($full, [int]($r.Width * $s), [int]($r.Height * $s))
    $ms = New-Object IO.MemoryStream
    $small.Save($ms, [Drawing.Imaging.ImageFormat]::Jpeg)
    "screen origin=($($r.X),$($r.Y)) scale=$s (screen = origin + image / scale)"
    [Convert]::ToBase64String($ms.ToArray())
  }
}
