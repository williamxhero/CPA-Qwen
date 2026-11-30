param(
    [string]$TaskName = 'QwenQuotaRefresh',
    [Parameter(Mandatory=$true)][string]$DeployDirectory,
    [string]$WrapperSource,
    [string]$QuotaExecutable,
    [string]$BlPath,
    [string]$CacheFile,
    [string]$StateFile,
    [string]$Principal,
    [ValidateRange(1,4)][int]$IntervalMinutes = 3,
    [string]$TaskAdapterPath,
    [switch]$PlanOnly,
    [switch]$Rollback,
    [switch]$ConfirmConfigChange
)
$ErrorActionPreference='Stop'
$utf8=New-Object Text.UTF8Encoding($false)
if(-not $WrapperSource){$WrapperSource=Join-Path (Split-Path -Parent $PSCommandPath) 'refresh-qwen-quota.ps1'}

# ---- task store seam -------------------------------------------------------
# The default implementation is the root-folder Windows Task Scheduler task.
# Focused tests replace it with a file-backed adapter through -TaskAdapterPath;
# production never sets that parameter.
function Get-QwenTaskRecord([string]$Name){
    $task=Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction SilentlyContinue
    if($null -eq $task){return $null}
    $action=$task.Actions|Select-Object -First 1
    $trigger=$task.Triggers|Select-Object -First 1
    $interval=''
    if($trigger -and $trigger.Repetition -and $trigger.Repetition.Interval){$interval=[string]$trigger.Repetition.Interval}
    return [pscustomobject]@{
        TaskName=[string]$task.TaskName; TaskPath=[string]$task.TaskPath; Execute=[string]$action.Execute; Arguments=[string]$action.Arguments
        State=[string]$task.State; PrincipalUserId=[string]$task.Principal.UserId; LogonType=[string]$task.Principal.LogonType; RunLevel=[string]$task.Principal.RunLevel
        Interval=$interval; MultipleInstances=[string]$task.Settings.MultipleInstances; ExecutionTimeLimit=[string]$task.Settings.ExecutionTimeLimit
        StartWhenAvailable=[bool]$task.Settings.StartWhenAvailable; DisallowStartIfOnBatteries=[bool]$task.Settings.DisallowStartIfOnBatteries
        StopIfGoingOnBatteries=[bool]$task.Settings.StopIfGoingOnBatteries; Xml=(Export-ScheduledTask -TaskName $Name -TaskPath '\')
    }
}
function Get-QwenTaskRecords {
    foreach($task in @(Get-ScheduledTask -ErrorAction SilentlyContinue)){
        $action=$task.Actions|Select-Object -First 1
        $trigger=$task.Triggers|Select-Object -First 1
        $interval=''
        if($trigger -and $trigger.Repetition -and $trigger.Repetition.Interval){$interval=[string]$trigger.Repetition.Interval}
        [pscustomobject]@{TaskName=[string]$task.TaskName;TaskPath=[string]$task.TaskPath;Execute=[string]$action.Execute;Arguments=[string]$action.Arguments;State=[string]$task.State;Interval=$interval}
    }
}
function Save-QwenTaskRecord($Record){
    if($Record.Restore){
        Register-ScheduledTask -TaskName $Record.TaskName -Xml $Record.Xml -Force | Out-Null
        return
    }
    $action=New-ScheduledTaskAction -Execute $Record.Execute -Argument $Record.Arguments
    # -Once plus an explicit interval keeps a single repeating trigger; the
    # installed definition is read back below instead of trusting the builder.
    $trigger=New-ScheduledTaskTrigger -Once -At (Get-Date).AddMinutes(1) -RepetitionInterval (New-TimeSpan -Minutes $Record.IntervalMinutes)
    $settings=New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit (New-TimeSpan -Minutes 5)
    $settings.StartWhenAvailable=[bool]$Record.StartWhenAvailable
    $settings.DisallowStartIfOnBatteries=[bool]$Record.DisallowStartIfOnBatteries
    $settings.StopIfGoingOnBatteries=[bool]$Record.StopIfGoingOnBatteries
    $principal=New-ScheduledTaskPrincipal -UserId $Record.PrincipalUserId -LogonType $Record.LogonType -RunLevel $Record.RunLevel
    Register-ScheduledTask -TaskName $Record.TaskName -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
}
function Remove-QwenTaskRecord([string]$Name){Unregister-ScheduledTask -TaskName $Name -TaskPath '\' -Confirm:$false}
# A test adapter replaces the four task-store functions above; it is sourced
# only after the defaults exist so overrides win.
if($TaskAdapterPath){. $TaskAdapterPath}

# ---- desired definition ----------------------------------------------------
function Get-DeployPaths([string]$Directory){
    return [pscustomobject]@{
        Directory=$Directory
        Wrapper=(Join-Path $Directory 'refresh-qwen-quota.ps1')
        Launcher=(Join-Path $Directory 'refresh-qwen-quota-hidden.vbs')
        Config=(Join-Path $Directory 'refresh.config.json')
        Receipt=(Join-Path $Directory 'install-receipt.json')
        Readback=(Join-Path $Directory 'install-readback.json')
    }
}
function Get-ManagedAction([string]$LauncherPath){
    return [pscustomobject]@{Execute=(Join-Path $env:SystemRoot 'System32\wscript.exe');Arguments='//B //Nologo "'+$LauncherPath+'"'}
}
function Test-ManagedRecord($Record,[string]$LauncherPath){
    if($null -eq $Record){return $true}
    $action=Get-ManagedAction $LauncherPath
    return ($Record.Execute -ieq $action.Execute -and $Record.Arguments -ieq $action.Arguments)
}
function Get-WrapperArgument([string]$CommandLine,[string]$Name){
    if($CommandLine -match ('-'+[Regex]::Escape($Name)+'\s+"([^"]*)"')){return $matches[1]}
    return $null
}
# The launcher is a single VBScript string literal: every embedded double quote
# is doubled, so paths with spaces, '&' or ';' stay one exact argument and no
# cmd.exe layer can re-parse them.
function Get-LauncherText($Paths,$Wanted){
    $quotaArgument=' -QuotaExecutable ""'+$Wanted.QuotaExecutable+'"" -BlPath ""'+$Wanted.BlPath+'"" -CacheFile ""'+$Wanted.CacheFile+'""'
    if($Wanted.StateFile){$quotaArgument+=' -StateFile ""'+$Wanted.StateFile+'""'}
    $powerShell=Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $content='""'+$powerShell+'"" -NoProfile -NonInteractive -ExecutionPolicy Bypass -WindowStyle Hidden -File ""'+$Paths.Wrapper+'""'+$quotaArgument
    # Built outside the array literal: inside @(...) the comma operator binds
    # tighter than '+', which would split this line into several elements.
    $runLine='result = sh.Run("'+$content+'", 0, True)'
    return @(
        'Option Explicit',
        'Dim sh, result',
        'Set sh = CreateObject("WScript.Shell")',
        $runLine,
        'WScript.Quit result'
    ) -join "`r`n"
}
function Get-DesiredConfigText($Wanted,[int]$Interval){
    return ([ordered]@{quotaExecutable=[string]$Wanted.QuotaExecutable;blPath=[string]$Wanted.BlPath;cacheFile=[string]$Wanted.CacheFile;stateFile=[string]$Wanted.StateFile;intervalMinutes=$Interval}|ConvertTo-Json -Depth 4)
}
# Preserve the cache/helper configuration of the existing install: the owned
# config receipt first, then the legacy launcher command line.
function Read-InstalledConfig([string]$Directory){
    $config=Join-Path $Directory 'refresh.config.json'
    if(Test-Path -LiteralPath $config){
        $value=Get-Content -LiteralPath $config -Raw|ConvertFrom-Json
        return [pscustomobject]@{QuotaExecutable=[string]$value.quotaExecutable;BlPath=[string]$value.blPath;CacheFile=[string]$value.cacheFile;StateFile=[string]$value.stateFile;IntervalMinutes=[int]$value.intervalMinutes;Source='receipt'}
    }
    foreach($legacy in @('refresh-qwen-quota.cmd','refresh-qwen-quota.cmd.bak')){
        $path=Join-Path $Directory $legacy
        if(-not(Test-Path -LiteralPath $path)){continue}
        $line=Get-Content -LiteralPath $path -Raw
        $quota=Get-WrapperArgument $line 'QuotaExecutable'
        if(-not $quota){continue}
        return [pscustomobject]@{QuotaExecutable=$quota;BlPath=[string](Get-WrapperArgument $line 'BlPath');CacheFile=[string](Get-WrapperArgument $line 'CacheFile');StateFile=[string](Get-WrapperArgument $line 'StateFile');IntervalMinutes=0;Source=$legacy}
    }
    return $null
}
function Test-SameText($A,$B){return ([string]$A -ieq [string]$B)}
function Get-FileHashText([string]$Path){if(Test-Path -LiteralPath $Path){return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash}return ''}

# ---- backup and rollback ---------------------------------------------------
function Get-LatestBackup([string]$Directory){
    if(-not(Test-Path -LiteralPath $Directory)){return $null}
    return Get-ChildItem -LiteralPath $Directory -Directory -Filter 'backup-*'|Sort-Object Name -Descending|Select-Object -First 1
}
function Restore-Backup([string]$BackupPath,[string]$Directory){
    $manifestPath=Join-Path $BackupPath 'manifest.json'
    if(-not(Test-Path -LiteralPath $manifestPath)){throw 'backup has no manifest.json'}
    $manifest=Get-Content -LiteralPath $manifestPath -Raw|ConvertFrom-Json
    foreach($file in @($manifest.files)){
        $destination=Join-Path $Directory $file.name
        if($file.present){
            $source=Join-Path $BackupPath $file.name
            if(-not(Test-Path -LiteralPath $source)){throw ('backup is missing '+$file.name)}
            Copy-Item -LiteralPath $source -Destination $destination -Force
            if(-not(Test-SameText (Get-FileHashText $destination) $file.sha256)){throw ('restored file hash mismatch: '+$file.name)}
        }elseif(Test-Path -LiteralPath $destination){Remove-Item -LiteralPath $destination -Force}
    }
    $before=Join-Path $BackupPath 'before-task.json'
    $snapshot=if(Test-Path -LiteralPath $before){Get-Content -LiteralPath $before -Raw|ConvertFrom-Json}else{throw 'backup has no before-task.json'}
    if($snapshot.present){
        if(-not([string]$snapshot.xml)){throw 'backup has no exported task definition to restore'}
        Save-QwenTaskRecord ([pscustomobject]@{TaskName=$TaskName;Restore=$true;Xml=$snapshot.xml})
        $restored=Get-QwenTaskRecord $TaskName
        if($null -eq $restored){throw 'rollback did not restore the scheduled task'}
        if($restored.TaskPath -ne '\'){throw 'rollback restored the task outside the root folder'}
        foreach($field in @('Execute','Arguments')){if(-not(Test-SameText $restored.$field $snapshot.$field)){throw ('rollback mismatch: '+$field)}}
        if(-not(Test-SameText $restored.Interval $snapshot.Interval)){throw 'rollback mismatch: cadence'}
        if(-not(Test-SameText $restored.PrincipalUserId $snapshot.PrincipalUserId)){throw 'rollback mismatch: principal'}
    }else{
        if(Get-QwenTaskRecord $TaskName){Remove-QwenTaskRecord $TaskName}
    }
}
function Write-Backup([string]$Directory,[string]$TaskName,$Existing,$Paths){
    $backup=Join-Path $Directory ('backup-'+[DateTime]::UtcNow.ToString('yyyyMMddHHmmss')+'-'+[guid]::NewGuid().ToString('N').Substring(0,8))
    [IO.Directory]::CreateDirectory($backup)|Out-Null
    $files=@()
    foreach($path in @($Paths.Wrapper,$Paths.Launcher,$Paths.Config,$Paths.Receipt,$Paths.Readback)){
        $name=Split-Path -Leaf $path
        $present=Test-Path -LiteralPath $path
        if($present){Copy-Item -LiteralPath $path -Destination (Join-Path $backup $name) -Force}
        $files+=[ordered]@{name=$name;present=$present;sha256=if($present){(Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash}else{''}}
    }
    $snapshot=[ordered]@{present=($null -ne $Existing);xml=if($Existing){$Existing.Xml}else{''}}
    if($Existing){foreach($field in @('Execute','Arguments','Interval','PrincipalUserId','LogonType','RunLevel','State')){$snapshot[$field]=[string]$Existing.$field}}
    [IO.File]::WriteAllText((Join-Path $backup 'before-task.json'),($snapshot|ConvertTo-Json -Depth 5),$utf8)
    [IO.File]::WriteAllText((Join-Path $backup 'manifest.json'),([ordered]@{createdAt=[DateTime]::UtcNow.ToString('o');files=$files}|ConvertTo-Json -Depth 5),$utf8)
    return $backup
}

# ---- main ------------------------------------------------------------------
if($Rollback){
    if(-not(Test-Path -LiteralPath $DeployDirectory)){throw 'rollback needs an existing deploy directory'}
    $backup=Get-LatestBackup $DeployDirectory
    if($null -eq $backup){throw 'rollback needs a backup directory next to the installed files'}
    Restore-Backup $backup.FullName $DeployDirectory
    Write-Output ('ROLLED BACK '+$backup.Name+' for task '+$TaskName)
    exit 0
}

$paths=Get-DeployPaths $DeployDirectory
if(-not(Test-Path -LiteralPath $WrapperSource)){throw ('wrapper source not found: '+$WrapperSource)}
$installed=Read-InstalledConfig $DeployDirectory
$existing=Get-QwenTaskRecord $TaskName
$action=Get-ManagedAction $paths.Launcher
$managed=$existing -and (Test-ManagedRecord $existing $paths.Launcher)

# Preservation: explicit parameters win, otherwise the existing install supplies
# the value. A first install from the legacy launcher keeps the same cache and
# helper paths; a first install without any source fails closed.
$wanted=[ordered]@{}
$explicit=@{QuotaExecutable=$QuotaExecutable;BlPath=$BlPath;CacheFile=$CacheFile;StateFile=$StateFile}
foreach($name in @('QuotaExecutable','BlPath','CacheFile','StateFile')){
    $bound=$PSBoundParameters.ContainsKey($name)
    $wanted[$name]=if($bound){[string]$explicit[$name]}elseif($installed){[string]$installed.$name}else{$null}
    if($null -eq $wanted[$name] -and $name -ne 'StateFile'){throw ('missing '+$name+': pass it explicitly or install over an existing configuration')}
}
$changed=$false
if($installed){
    $changed=-not((Test-SameText $installed.QuotaExecutable $wanted.QuotaExecutable) -and (Test-SameText $installed.BlPath $wanted.BlPath) -and (Test-SameText $installed.CacheFile $wanted.CacheFile) -and (Test-SameText $installed.StateFile $wanted.StateFile))
}
if($changed -and -not $ConfirmConfigChange){throw 'cache/helper configuration would change; rerun with -ConfirmConfigChange to accept it'}

if(-not(Test-Path -LiteralPath $wanted.QuotaExecutable)){throw ('quota helper not found: '+$wanted.QuotaExecutable)}
if(-not(Test-Path -LiteralPath $wanted.BlPath)){throw ('official CLI not found: '+$wanted.BlPath)}

# Fail closed instead of double-writing or editing a task this installer does
# not own: any non-managed action is rejected, even next to a stale receipt.
if($existing -and -not $managed){throw ('unexpected task definition for '+$TaskName+'; refusing to overwrite '+$existing.Execute+' '+$existing.Arguments)}
if($existing -and $existing.State -eq 'Running'){throw ('task '+$TaskName+' is currently running; rerun when it is idle')}
$conflicts=@()
foreach($record in @(Get-QwenTaskRecords)){
    if($null -eq $record){continue}
    if($record.TaskName -eq $TaskName -and $record.TaskPath -eq '\'){continue}
    if(([string]$record.Arguments).IndexOf($DeployDirectory,[StringComparison]::OrdinalIgnoreCase) -ge 0 -or
       ([string]$record.Execute).IndexOf($DeployDirectory,[StringComparison]::OrdinalIgnoreCase) -ge 0 -or
       ([string]$record.Arguments).IndexOf($wanted.CacheFile,[StringComparison]::OrdinalIgnoreCase) -ge 0){
        $conflicts+=$record.TaskName
    }
}
if($conflicts.Count -ne 0){throw ('another task already owns this refresh target: '+(($conflicts|Sort-Object) -join ', '))}

$principalUser=if($Principal){$Principal}elseif($existing -and $existing.PrincipalUserId){$existing.PrincipalUserId}else{[Security.Principal.WindowsIdentity]::GetCurrent().Name}
$logonType=if($existing -and $existing.LogonType){$existing.LogonType}else{'Interactive'}
$runLevel=if($existing -and $existing.RunLevel){$existing.RunLevel}else{'Limited'}
$settings=[ordered]@{
    StartWhenAvailable=if($existing){$existing.StartWhenAvailable}else{$false}
    DisallowStartIfOnBatteries=if($existing){$existing.DisallowStartIfOnBatteries}else{$true}
    StopIfGoingOnBatteries=if($existing){$existing.StopIfGoingOnBatteries}else{$true}
}
$plan=[ordered]@{
    taskName=$TaskName;cadenceMinutes=$IntervalMinutes;principal=$principalUser;logonType=$logonType;runLevel=$runLevel
    execute=$action.Execute;arguments=$action.Arguments;deployDirectory=$DeployDirectory
    quotaExecutable=$wanted.QuotaExecutable;blPath=$wanted.BlPath;cacheFile=$wanted.CacheFile;stateFile=$wanted.StateFile
    queryTimeoutSeconds=15;multipleInstances='IgnoreNew';executionTimeLimit='PT5M'
}
if($PlanOnly){
    Write-Output ($plan|ConvertTo-Json -Depth 5)
    exit 0
}

$launcherText=Get-LauncherText $paths $wanted
$configText=Get-DesiredConfigText $wanted $IntervalMinutes
$desiredInterval='PT'+$IntervalMinutes+'M'
$currentLauncher=if(Test-Path -LiteralPath $paths.Launcher){[IO.File]::ReadAllText($paths.Launcher)}else{''}
$currentConfig=if(Test-Path -LiteralPath $paths.Config){[IO.File]::ReadAllText($paths.Config)}else{''}
$alreadyCurrent=$managed -and
    $existing.PrincipalUserId -ieq $principalUser -and
    $existing.LogonType -ieq $logonType -and
    $existing.RunLevel -ieq $runLevel -and
    $existing.Interval -ieq $desiredInterval -and
    $existing.MultipleInstances -ieq 'IgnoreNew' -and
    (Test-SameText (Get-FileHashText $paths.Wrapper) (Get-FileHashText $WrapperSource)) -and
    $currentLauncher -ceq $launcherText -and
    $currentConfig -ceq $configText -and
    (Test-Path -LiteralPath $paths.Receipt) -and (Test-Path -LiteralPath $paths.Readback)

[IO.Directory]::CreateDirectory($DeployDirectory)|Out-Null
if($alreadyCurrent){
    Write-Output ('UNCHANGED '+$TaskName+': '+$action.Execute+' '+$action.Arguments+' every '+$IntervalMinutes+' minutes')
    exit 0
}

$backup=Write-Backup $DeployDirectory $TaskName $existing $paths
try{
    Copy-Item -LiteralPath $WrapperSource -Destination $paths.Wrapper -Force
    [IO.File]::WriteAllText($paths.Launcher,$launcherText,$utf8)
    [IO.File]::WriteAllText($paths.Config,$configText,$utf8)
    Save-QwenTaskRecord ([pscustomobject]@{
        TaskName=$TaskName;Execute=$action.Execute;Arguments=$action.Arguments;PrincipalUserId=$principalUser;LogonType=$logonType;RunLevel=$runLevel
        IntervalMinutes=$IntervalMinutes;StartWhenAvailable=$settings.StartWhenAvailable;DisallowStartIfOnBatteries=$settings.DisallowStartIfOnBatteries;StopIfGoingOnBatteries=$settings.StopIfGoingOnBatteries
    })
    $readback=Get-QwenTaskRecord $TaskName
    if($null -eq $readback){throw 'readback found no installed task'}
    if($readback.TaskPath -ne '\'){throw 'readback found the task outside the root folder'}
    if(-not(Test-SameText $readback.Execute $action.Execute)){throw 'readback mismatch: launcher executable'}
    if(-not(Test-SameText $readback.Arguments $action.Arguments)){throw 'readback mismatch: launcher arguments'}
    if(-not(Test-SameText $readback.Interval $desiredInterval)){throw ('readback mismatch: cadence '+$readback.Interval)}
    if(-not(Test-SameText $readback.MultipleInstances 'IgnoreNew')){throw 'readback mismatch: multiple instances policy'}
    if(-not(Test-SameText $readback.PrincipalUserId $principalUser)){throw 'readback mismatch: principal'}
}
catch{
    $failure=$_.Exception.Message
    $rollbackError=$null
    try{Restore-Backup $backup $DeployDirectory}catch{$rollbackError=$_.Exception.Message}
    if($rollbackError){throw ('install failed ('+$failure+') and rollback also failed: '+$rollbackError)}
    throw ('install failed and was rolled back: '+$failure)
}
[IO.File]::WriteAllText($paths.Readback,($readback|ConvertTo-Json -Depth 5),$utf8)
[IO.File]::WriteAllText($paths.Receipt,([ordered]@{installedAt=[DateTime]::UtcNow.ToString('o');plan=$plan;backup=$backup}|ConvertTo-Json -Depth 6),$utf8)
Write-Output ('INSTALLED '+$TaskName+': '+$action.Execute+' '+$action.Arguments+' every '+$IntervalMinutes+' minutes; backup '+$backup)
