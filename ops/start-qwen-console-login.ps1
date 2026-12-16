param(
    [string]$BlPath = '',
    [string]$DeployDirectory = 'C:\ProgramData\cpa-qwen-quota',
    [ValidateSet('domestic','international')][string]$ConsoleSite = 'domestic',
    [switch]$WaitForLogin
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
if(-not(Test-Path -LiteralPath $BlPath -PathType Leaf)){throw 'Official Bailian CLI not found.'}
$BlPath = (Resolve-Path -LiteralPath $BlPath).ProviderPath

function New-BlStartInfo([string]$Arguments) {
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = Join-Path $env:SystemRoot 'System32\cmd.exe'
    $info.Arguments = '/d /s /c ""{0}" {1}"' -f $BlPath, $Arguments
    $info.UseShellExecute = $false
    return $info
}

function Get-ConsoleLoginState {
    $probe = $null
    try {
        $info = New-BlStartInfo 'auth status --output json --quiet --timeout 5'
        $info.CreateNoWindow = $true
        $info.RedirectStandardOutput = $true
        $info.RedirectStandardError = $true
        $probe = [Diagnostics.Process]::Start($info)
        $output = $probe.StandardOutput.ReadToEndAsync()
        $diagnostics = $probe.StandardError.ReadToEndAsync()
        if (-not $probe.WaitForExit(10000)) {
            $probe.Kill()
            return 'status_unknown'
        }
        if ($probe.ExitCode -ne 0 -or -not $output.Wait(1000) -or -not $diagnostics.Wait(1000)) { return 'status_unknown' }
        $json = $output.Result
        if (-not $json.TrimStart().StartsWith('{')) { return 'status_unknown' }
        $status = ConvertFrom-Json -InputObject $json -ErrorAction Stop
    } catch {
        return 'status_unknown'
    } finally {
        if ($probe) { $probe.Dispose() }
    }

    if ($status.authenticated -isnot [bool] -or $status.config -isnot [string] -or
        $status.config_file -isnot [string] -or $null -ne $status.error) { return 'status_unknown' }
    if ($null -ne $status.console) {
        if ($status.authenticated -and $status.console.source -is [string] -and $status.console.source) {
            # The installed CLI reports local credential presence here. A transient
            # quota failure cannot prove that the saved console session is expired.
            if ($status.console.site -eq $ConsoleSite) { return 'console_configured' }
            return 'console_configured_other_site'
        }
        return 'status_unknown'
    }
    if ($null -ne $status.openapi -or $null -ne $status.aliyun) { return 'status_unknown' }
    if (-not $status.authenticated -and $null -eq $status.api_key) { return 'console_missing' }
    if ($status.authenticated -and $status.api_key.source -is [string] -and $status.api_key.source) {
        return 'console_missing'
    }
    return 'status_unknown'
}

$loginState = Get-ConsoleLoginState
if ($loginState -ne 'console_missing') {
    Write-Output ([ordered]@{started=$false;reason=$loginState;consoleSite=$ConsoleSite}|ConvertTo-Json -Compress)
    return
}

$start = New-BlStartInfo ('auth login --console --console-site ' + $ConsoleSite)
$process = [Diagnostics.Process]::Start($start)
if (-not $process) { throw 'Console login failed to start.' }
try {
    $result = [ordered]@{started=$true;pid=$process.Id;blPath=$BlPath;consoleSite=$ConsoleSite}
    if ($WaitForLogin) {
        $process.WaitForExit()
        $result.exitCode = $process.ExitCode
    }
    Write-Output ($result|ConvertTo-Json -Compress)
} finally {
    $process.Dispose()
}
