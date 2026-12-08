param(
    [string]$BlPath = '',
    [string]$DeployDirectory = 'C:\ProgramData\cpa-qwen-quota',
    [ValidateSet('domestic','international')][string]$ConsoleSite = 'domestic'
)
$ErrorActionPreference = 'Stop'
# Interactive console login for the refresh principal. Scheduled refresh stays
# silent; this entry is for CPA / operator-triggered browser sign-in only.
if(-not $BlPath){
    $config = Join-Path $DeployDirectory 'refresh.config.json'
    if(Test-Path -LiteralPath $config){
        $value = Get-Content -LiteralPath $config -Raw -Encoding utf8 | ConvertFrom-Json
        if($value.blPath){$BlPath = [string]$value.blPath}
    }
}
if(-not $BlPath){$BlPath = 'C:\ProgramData\bailian-cli\bl.cmd'}
if(-not(Test-Path -LiteralPath $BlPath)){throw ('official CLI not found: '+$BlPath)}
$arguments = @('/c','""'+$BlPath+'""','auth','login','--console','--console-site',$ConsoleSite)
$start = New-Object Diagnostics.ProcessStartInfo
$start.FileName = Join-Path $env:SystemRoot 'System32\cmd.exe'
$start.Arguments = ($arguments -join ' ')
$start.UseShellExecute = $false
$start.CreateNoWindow = $false
$process = New-Object Diagnostics.Process
$process.StartInfo = $start
if(-not $process.Start()){throw 'console login failed to start'}
Write-Output ([ordered]@{started=$true;pid=$process.Id;blPath=$BlPath;consoleSite=$ConsoleSite}|ConvertTo-Json -Compress)
