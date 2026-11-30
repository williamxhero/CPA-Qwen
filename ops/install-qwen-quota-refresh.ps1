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
function Get-ActionList($Task){
    return @(@($Task.Actions)|Where-Object {$null -ne $_}|ForEach-Object {[pscustomobject]@{Execute=[string]$_.Execute;Arguments=[string]$_.Arguments}})
}
function Get-RecordActions($Record){
    if($null -eq $Record){return @()}
    $property=$Record.PSObject.Properties['Actions']
    if($null -ne $property -and $null -ne $property.Value){return @($property.Value)}
    return @([pscustomobject]@{Execute=[string]$Record.Execute;Arguments=[string]$Record.Arguments})
}
function Get-RecordItemCount($Record,[string]$ItemName){
    if($null -eq $Record){return 0}
    $property=$Record.PSObject.Properties[$ItemName]
    if($null -eq $property -or $null -eq $property.Value){return 1}
    return [int]$property.Value
}
function Get-QwenTaskRecord([string]$Name){
    $task=Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction SilentlyContinue
    if($null -eq $task){return $null}
    $task=@($task)[0]
    # Every action and trigger is reported: a definition that gained a second
    # writer or a second schedule is no longer this installer's definition.
    $actions=@(Get-ActionList $task)
    $triggers=@(@($task.Triggers)|Where-Object {$null -ne $_})
    $action=if($actions.Count -gt 0){$actions[0]}else{$null}
    $trigger=if($triggers.Count -gt 0){$triggers[0]}else{$null}
    $interval=''
    if($trigger -and $trigger.Repetition -and $trigger.Repetition.Interval){$interval=[string]$trigger.Repetition.Interval}
    return [pscustomobject]@{
        TaskName=[string]$task.TaskName; TaskPath=[string]$task.TaskPath; Execute=[string]$action.Execute; Arguments=[string]$action.Arguments
        State=[string]$task.State; PrincipalUserId=[string]$task.Principal.UserId; LogonType=[string]$task.Principal.LogonType; RunLevel=[string]$task.Principal.RunLevel
        Interval=$interval; MultipleInstances=[string]$task.Settings.MultipleInstances; ExecutionTimeLimit=[string]$task.Settings.ExecutionTimeLimit
        StartWhenAvailable=[bool]$task.Settings.StartWhenAvailable; DisallowStartIfOnBatteries=[bool]$task.Settings.DisallowStartIfOnBatteries
        StopIfGoingOnBatteries=[bool]$task.Settings.StopIfGoingOnBatteries; ActionCount=$actions.Count; TriggerCount=$triggers.Count; Actions=$actions
        Xml=(Export-ScheduledTask -TaskName $Name -TaskPath '\')
    }
}
function Get-QwenTaskRecords {
    foreach($task in @(Get-ScheduledTask -ErrorAction SilentlyContinue)){
        $actions=@(Get-ActionList $task)
        $triggers=@(@($task.Triggers)|Where-Object {$null -ne $_})
        $action=if($actions.Count -gt 0){$actions[0]}else{$null}
        $trigger=if($triggers.Count -gt 0){$triggers[0]}else{$null}
        $interval=''
        if($trigger -and $trigger.Repetition -and $trigger.Repetition.Interval){$interval=[string]$trigger.Repetition.Interval}
        [pscustomobject]@{TaskName=[string]$task.TaskName;TaskPath=[string]$task.TaskPath;Execute=[string]$action.Execute;Arguments=[string]$action.Arguments;State=[string]$task.State;Interval=$interval;ActionCount=$actions.Count;TriggerCount=$triggers.Count;Actions=$actions}
    }
}
function Save-QwenTaskRecord($Record){
    if($Record.Restore){
        Register-ScheduledTask -TaskName $Record.TaskName -Xml $Record.Xml -Force | Out-Null
        # Registering a definition enables the task, so a definition that was
        # disabled before the install is disabled again instead of silently
        # re-enabled.
        if($Record.Disabled){Disable-ScheduledTask -TaskName $Record.TaskName -TaskPath '\'|Out-Null}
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
    if($Record.Disabled){Disable-ScheduledTask -TaskName $Record.TaskName -TaskPath '\'|Out-Null}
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
    if((Get-RecordItemCount $Record 'ActionCount') -ne 1 -or (Get-RecordItemCount $Record 'TriggerCount') -ne 1){return $false}
    $actions=@(Get-RecordActions $Record)
    if($actions.Count -ne 1){return $false}
    $action=Get-ManagedAction $LauncherPath
    return ($actions[0].Execute -ieq $action.Execute -and $actions[0].Arguments -ieq $action.Arguments)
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
# Task Scheduler reports its own canonical spelling of an account ('will' can
# read back as 'PC-HOME\will'). Equal text is enough; otherwise both spellings
# must resolve to the same SID. A name Windows cannot resolve never matches, so
# an unknown principal can neither pass the change guard nor the readback.
function Get-PrincipalSid([string]$Name){
    $text=[string]$Name
    if(-not $text){return $null}
    try{return (New-Object Security.Principal.SecurityIdentifier -ArgumentList $text)}catch{}
    try{return (New-Object Security.Principal.NTAccount -ArgumentList $text).Translate([Security.Principal.SecurityIdentifier])}catch{return $null}
}
function Test-SamePrincipal($A,$B){
    $left=[string]$A; $right=[string]$B
    if(-not $left -or -not $right){return $false}
    if($left -ieq $right){return $true}
    $leftSid=Get-PrincipalSid $left
    $rightSid=Get-PrincipalSid $right
    if($null -eq $leftSid -or $null -eq $rightSid){return $false}
    return ([string]$leftSid -ieq [string]$rightSid)
}
function Get-FileHashText([string]$Path){if(Test-Path -LiteralPath $Path){return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash}return ''}

# ---- backup and rollback ---------------------------------------------------
# A backup is applied only when the current install receipt names it, its
# manifest describes exactly the files this installer owns, every recorded hash
# still matches and the task it restores is the task this install owns.
# Validation ends before the first byte is written.
function Get-OwnedFileNames($Paths){
    $names=@()
    foreach($key in @('Wrapper','Launcher','Config','Receipt','Readback')){$names+=(Split-Path -Leaf $Paths.$key)}
    return $names
}
function Read-BackupJson([string]$Path,[string]$What){
    if(-not(Test-Path -LiteralPath $Path -PathType Leaf)){throw ($What+' is missing')}
    try{return (Get-Content -LiteralPath $Path -Raw|ConvertFrom-Json)}catch{throw ($What+' is not readable JSON')}
}
function Test-OwnedRegularFile([string]$Path){
    $item=Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
    if($null -eq $item -or $item.PSIsContainer){return $false}
    return (($item.Attributes -band [IO.FileAttributes]::ReparsePoint) -eq 0)
}
function Assert-OwnedBackupDirectory([string]$BackupPath,[string]$Directory){
    $full=[IO.Path]::GetFullPath($BackupPath)
    if(-not(Test-SameText ([IO.Path]::GetDirectoryName($full)) ([IO.Path]::GetFullPath($Directory).TrimEnd('\')))){throw 'rollback backup is not inside the deploy directory'}
    if([IO.Path]::GetFileName($full) -notmatch '^backup-\d{14}-[0-9a-f]{8}$'){throw 'rollback backup is not an installer backup'}
    $item=Get-Item -LiteralPath $full -Force -ErrorAction SilentlyContinue
    if($null -eq $item -or -not $item.PSIsContainer){throw 'rollback backup directory is missing'}
    if(($item.Attributes -band [IO.FileAttributes]::ReparsePoint) -ne 0){throw 'rollback backup directory is not a regular directory'}
    return $full
}
function Get-RestorePlan([string]$BackupPath,[string]$Directory,$Paths){
    $owned=@(Get-OwnedFileNames $Paths)
    $manifest=Read-BackupJson (Join-Path $BackupPath 'manifest.json') 'backup manifest'
    $entries=@($manifest.files)
    if($entries.Count -ne $owned.Count){throw 'backup manifest does not describe the owned files'}
    $files=@()
    foreach($entry in $entries){
        $name=[string]$entry.name
        if(-not($owned -contains $name)){throw ('backup manifest names a file this installer does not own: '+$name)}
        if($null -eq $entry.present){throw ('backup manifest has no present flag for: '+$name)}
        if(@($files|Where-Object {$_.Name -eq $name}).Count -ne 0){throw ('backup manifest repeats the owned file: '+$name)}
        $item=[pscustomobject]@{Name=$name;Present=[bool]$entry.present;Source='';Sha256='';Destination=(Join-Path $Directory $name)}
        if($item.Present){
            $source=Join-Path $BackupPath $name
            if(-not(Test-OwnedRegularFile $source)){throw ('backup is missing a regular file: '+$name)}
            $hash=(Get-FileHash -LiteralPath $source -Algorithm SHA256).Hash
            if(-not(Test-SameText $hash ([string]$entry.sha256))){throw ('backup file hash mismatch: '+$name)}
            $item.Source=$source; $item.Sha256=$hash
        }
        $files+=$item
    }
    $snapshot=Read-BackupJson (Join-Path $BackupPath 'before-task.json') 'backup task snapshot'
    if($null -eq $snapshot.present){throw 'backup task snapshot has no present flag'}
    if($snapshot.present){
        foreach($field in @('Execute','Arguments','Interval','PrincipalUserId','TaskName','TaskPath','Xml')){
            if(-not([string]$snapshot.$field)){throw ('backup task snapshot is missing '+$field)}
        }
        if(-not(Test-SameText $snapshot.TaskPath '\')){throw 'backup task snapshot was taken outside the root folder'}
        $uri=[Regex]::Match([string]$snapshot.Xml,'<URI>([^<]*)</URI>')
        if($uri.Success -and -not(Test-SameText $uri.Groups[1].Value ('\'+[string]$snapshot.TaskName))){throw 'backup task snapshot holds another task definition'}
    }
    return [pscustomobject]@{Files=$files;Snapshot=$snapshot}
}
function Set-OwnedFileWritable([string]$Path){
    if(-not(Test-Path -LiteralPath $Path)){return}
    $item=Get-Item -LiteralPath $Path -Force
    if($item.IsReadOnly){$item.IsReadOnly=$false}
}
function Restore-Backup([string]$BackupPath,[string]$Directory,$Paths,[string]$Name){
    $plan=Get-RestorePlan $BackupPath $Directory $Paths
    foreach($file in @($plan.Files)){
        if($file.Present){
            Set-OwnedFileWritable $file.Destination
            Copy-Item -LiteralPath $file.Source -Destination $file.Destination -Force
        }elseif(Test-Path -LiteralPath $file.Destination){
            Set-OwnedFileWritable $file.Destination
            Remove-Item -LiteralPath $file.Destination -Force
        }
    }
    $snapshot=$plan.Snapshot
    if($snapshot.present){
        $disabled=([string]$snapshot.State -eq 'Disabled')
        Save-QwenTaskRecord ([pscustomobject]@{TaskName=$Name;Restore=$true;Xml=[string]$snapshot.Xml;Disabled=$disabled})
        $record=Get-QwenTaskRecord $Name
        if($null -eq $record){throw 'rollback did not restore the scheduled task'}
        if(-not(Test-SameText $record.TaskName $Name)){throw 'rollback restored another task'}
        if(-not(Test-SameText $record.TaskPath '\')){throw 'rollback restored the task outside the root folder'}
        foreach($field in @('Execute','Arguments','Interval')){
            if(-not(Test-SameText $record.$field $snapshot.$field)){throw ('rollback mismatch: '+$field)}
        }
        if(-not(Test-SamePrincipal $record.PrincipalUserId $snapshot.PrincipalUserId)){throw 'rollback mismatch: PrincipalUserId'}
        if($disabled -ne ([string]$record.State -eq 'Disabled')){throw 'rollback mismatch: enabled state'}
    }else{
        if(Get-QwenTaskRecord $Name){Remove-QwenTaskRecord $Name}
        if(Get-QwenTaskRecord $Name){throw 'rollback did not remove the installed task'}
    }
    foreach($file in @($plan.Files)){
        if($file.Present){
            if(-not(Test-SameText (Get-FileHashText $file.Destination) $file.Sha256)){throw ('rollback did not restore '+$file.Name)}
        }elseif(Test-Path -LiteralPath $file.Destination){throw ('rollback kept a file that did not exist before: '+$file.Name)}
    }
}
function Write-Backup([string]$Directory,[string]$Name,$Existing,$Paths){
    $backup=Join-Path $Directory ('backup-'+[DateTime]::UtcNow.ToString('yyyyMMddHHmmss')+'-'+[guid]::NewGuid().ToString('N').Substring(0,8))
    [IO.Directory]::CreateDirectory($backup)|Out-Null
    $files=@()
    foreach($path in @($Paths.Wrapper,$Paths.Launcher,$Paths.Config,$Paths.Receipt,$Paths.Readback)){
        $leaf=Split-Path -Leaf $path
        $present=Test-Path -LiteralPath $path
        if($present -and -not(Test-OwnedRegularFile $path)){throw ('install target is not the owned regular file: '+$leaf)}
        if($present){Copy-Item -LiteralPath $path -Destination (Join-Path $backup $leaf) -Force}
        $files+=[ordered]@{name=$leaf;present=$present;sha256=if($present){(Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash}else{''}}
    }
    $snapshot=[ordered]@{present=($null -ne $Existing);TaskName=$Name;TaskPath='\';xml=if($Existing){$Existing.Xml}else{''}}
    if($Existing){foreach($field in @('Execute','Arguments','Interval','PrincipalUserId','LogonType','RunLevel','State')){$snapshot[$field]=[string]$Existing.$field}}
    [IO.File]::WriteAllText((Join-Path $backup 'before-task.json'),($snapshot|ConvertTo-Json -Depth 5),$utf8)
    [IO.File]::WriteAllText((Join-Path $backup 'manifest.json'),([ordered]@{createdAt=[DateTime]::UtcNow.ToString('o');files=$files}|ConvertTo-Json -Depth 5),$utf8)
    return $backup
}

# ---- main ------------------------------------------------------------------
$paths=Get-DeployPaths $DeployDirectory
if($Rollback){
    if(-not(Test-Path -LiteralPath $DeployDirectory)){throw 'rollback needs an existing deploy directory'}
    # Only the backup that the current install receipt recorded is a rollback
    # candidate: a newer or older backup-<utc>-<id> directory that this install
    # never wrote is unrelated history and is never applied.
    $receipt=Read-BackupJson $paths.Receipt 'current install receipt'
    if($null -eq $receipt.plan -or -not([string]$receipt.backup)){throw 'current install receipt does not record an install and its backup'}
    if(-not(Test-SameText ([string]$receipt.plan.taskName) $TaskName)){throw 'current install receipt belongs to another task'}
    if(-not(Test-SameText ([string]$receipt.plan.deployDirectory) ([IO.Path]::GetFullPath($DeployDirectory)))){throw 'current install receipt belongs to another deploy directory'}
    $backupPath=Assert-OwnedBackupDirectory ([string]$receipt.backup) $DeployDirectory
    $current=Get-QwenTaskRecord $TaskName
    if($current -and $current.State -eq 'Running'){throw ('task '+$TaskName+' is currently running; rerun when it is idle')}
    if($current -and -not(Test-SameText $current.Execute ([string]$receipt.plan.execute))){throw 'the installed task was replaced; refusing to roll back over it'}
    if($current -and -not(Test-SameText $current.Arguments ([string]$receipt.plan.arguments))){throw 'the installed task was replaced; refusing to roll back over it'}
    try{Restore-Backup $backupPath $DeployDirectory $paths $TaskName}
    catch{throw ('rollback failed: '+$_.Exception.Message)}
    Write-Output ('ROLLED BACK '+[IO.Path]::GetFileName($backupPath)+' for task '+$TaskName)
    exit 0
}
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
if($existing -and -not $managed){throw ('unexpected task definition for '+$TaskName+' at '+$existing.TaskPath+'; refusing to overwrite a task this installer does not own')}
if($existing -and $existing.State -eq 'Running'){throw ('task '+$TaskName+' is currently running; rerun when it is idle')}
# Competing writers: every action of every task is inspected, and a task that
# carries this name in another folder makes the name ambiguous, so it fails too.
$conflicts=@()
foreach($record in @(Get-QwenTaskRecords)){
    if($null -eq $record){continue}
    if($record.TaskName -eq $TaskName -and $record.TaskPath -eq '\'){continue}
    $label=[string]$record.TaskName
    if($record.TaskPath -ne '\'){$label+=' at '+[string]$record.TaskPath}
    if($record.TaskName -eq $TaskName){$conflicts+=$label;continue}
    # The scan uses its own variable: reusing $action would replace the desired
    # managed action with the last action of any unrelated task (a COM handler
    # has no Execute at all).
    foreach($scannedAction in @(Get-RecordActions $record)){
        if(([string]$scannedAction.Arguments).IndexOf($DeployDirectory,[StringComparison]::OrdinalIgnoreCase) -ge 0 -or
           ([string]$scannedAction.Execute).IndexOf($DeployDirectory,[StringComparison]::OrdinalIgnoreCase) -ge 0 -or
           ([string]$scannedAction.Arguments).IndexOf($wanted.CacheFile,[StringComparison]::OrdinalIgnoreCase) -ge 0){
            $conflicts+=$label
            break
        }
    }
}
if($conflicts.Count -ne 0){throw ('another task already owns this refresh target: '+(($conflicts|Sort-Object) -join ', '))}

$principalUser=if($Principal){$Principal}elseif($existing -and $existing.PrincipalUserId){$existing.PrincipalUserId}else{[Security.Principal.WindowsIdentity]::GetCurrent().Name}
if($Principal -and $existing -and $existing.PrincipalUserId -and -not(Test-SamePrincipal $existing.PrincipalUserId $Principal) -and -not $ConfirmConfigChange){
    throw 'principal would change from the installed task user; rerun with -ConfirmConfigChange to accept it'
}
# A disabled task stays disabled: registering a definition enables it, so the
# previous state is part of the desired definition and is read back.
$disabled=[bool]($existing -and $existing.State -eq 'Disabled')
$logonType=if($existing -and $existing.LogonType){$existing.LogonType}else{'Interactive'}
$runLevel=if($existing -and $existing.RunLevel){$existing.RunLevel}else{'Limited'}
$settings=[ordered]@{
    StartWhenAvailable=if($existing){$existing.StartWhenAvailable}else{$false}
    DisallowStartIfOnBatteries=if($existing){$existing.DisallowStartIfOnBatteries}else{$true}
    StopIfGoingOnBatteries=if($existing){$existing.StopIfGoingOnBatteries}else{$true}
}
$plan=[ordered]@{
    taskName=$TaskName;cadenceMinutes=$IntervalMinutes;principal=$principalUser;logonType=$logonType;runLevel=$runLevel;disabled=$disabled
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
    (Test-SamePrincipal $existing.PrincipalUserId $principalUser) -and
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
        TaskName=$TaskName;Execute=$action.Execute;Arguments=$action.Arguments;PrincipalUserId=$principalUser;LogonType=$logonType;RunLevel=$runLevel;Disabled=$disabled
        IntervalMinutes=$IntervalMinutes;StartWhenAvailable=$settings.StartWhenAvailable;DisallowStartIfOnBatteries=$settings.DisallowStartIfOnBatteries;StopIfGoingOnBatteries=$settings.StopIfGoingOnBatteries
    })
    $readback=Get-QwenTaskRecord $TaskName
    if($null -eq $readback){throw 'readback found no installed task'}
    if($readback.TaskPath -ne '\'){throw 'readback found the task outside the root folder'}
    if(-not(Test-SameText $readback.Execute $action.Execute)){throw 'readback mismatch: launcher executable'}
    if(-not(Test-SameText $readback.Arguments $action.Arguments)){throw 'readback mismatch: launcher arguments'}
    if(-not(Test-SameText $readback.Interval $desiredInterval)){throw ('readback mismatch: cadence '+$readback.Interval)}
    if(-not(Test-SameText $readback.MultipleInstances 'IgnoreNew')){throw 'readback mismatch: multiple instances policy'}
    if(-not(Test-SamePrincipal $readback.PrincipalUserId $principalUser)){throw 'readback mismatch: principal'}
    if(-not(Test-SameText $readback.LogonType $logonType)){throw 'readback mismatch: logon type'}
    if(-not(Test-SameText $readback.RunLevel $runLevel)){throw 'readback mismatch: run level'}
    if(([bool]$readback.DisallowStartIfOnBatteries) -ne ([bool]$settings.DisallowStartIfOnBatteries)){throw 'readback mismatch: start on batteries policy'}
    if(([bool]$readback.StopIfGoingOnBatteries) -ne ([bool]$settings.StopIfGoingOnBatteries)){throw 'readback mismatch: stop on batteries policy'}
    if(([bool]$readback.StartWhenAvailable) -ne ([bool]$settings.StartWhenAvailable)){throw 'readback mismatch: start when available policy'}
    if((Get-RecordItemCount $readback 'ActionCount') -ne 1 -or (Get-RecordItemCount $readback 'TriggerCount') -ne 1){throw 'readback mismatch: the task has more than one action or trigger'}
    if($disabled -and -not(Test-SameText $readback.State 'Disabled')){throw 'readback mismatch: enabled state'}
    # The receipt and the readback are part of the cutover: a failure to write
    # either one rolls the whole install back instead of leaving a half applied
    # definition behind.
    [IO.File]::WriteAllText($paths.Readback,($readback|ConvertTo-Json -Depth 5),$utf8)
    [IO.File]::WriteAllText($paths.Receipt,([ordered]@{installedAt=[DateTime]::UtcNow.ToString('o');plan=$plan;backup=$backup}|ConvertTo-Json -Depth 6),$utf8)
    $written=Read-BackupJson $paths.Receipt 'written install receipt'
    if($null -eq $written.plan -or -not(Test-SameText ([string]$written.backup) $backup)){throw 'install receipt readback mismatch'}
    if($null -eq (Read-BackupJson $paths.Readback 'written readback')){throw 'install readback is empty'}
}
catch{
    $failure=$_.Exception.Message
    $rollbackError=$null
    try{Restore-Backup $backup $DeployDirectory $paths $TaskName}catch{$rollbackError=$_.Exception.Message}
    if($rollbackError){throw ('install failed ('+$failure+') and rollback also failed: '+$rollbackError)}
    throw ('install failed and was rolled back: '+$failure)
}
Write-Output ('INSTALLED '+$TaskName+': '+$action.Execute+' '+$action.Arguments+' every '+$IntervalMinutes+' minutes; backup '+$backup)
