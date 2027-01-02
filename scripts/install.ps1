#Requires -Version 5.1
<#
.SYNOPSIS
  Orchestrator CLI installer for Windows: the `ao` command and its daemon, no
  desktop app.

.DESCRIPTION
  Installs a local headless host package zip under %USERPROFILE%\.ao\host after
  checking its SHA-256, and writes ao.cmd into %USERPROFILE%\.local\bin. No
  administrator rights, nothing outside those two folders.

  Safe to re-run: each run installs the bundle next to the old one and points
  ~\.ao\host\current at it.

  Build the bundle on any machine with: cd frontend; npm run build:host
  (with frontend\dist-host holding a Windows daemon build).

.EXAMPLE
  .\install.ps1 -Bundle .\ao-host-windows-x64.zip -Sha256 <hex>

.EXAMPLE
  .\install.ps1 -Bundle .\ao-host-windows-x64.zip -Sha256 <hex> -NoPath
#>
[CmdletBinding()]
param(
	[Parameter(Mandatory = $true)]
	[string]$Bundle,
	[Parameter(Mandatory = $true)]
	[string]$Sha256,
	[switch]$NoPath,
	[switch]$Help
)

$ErrorActionPreference = "Stop"

if ($Help) {
	@"
Usage: install.ps1 -Bundle FILE -Sha256 HEX [-NoPath]
Installs a local Orchestrator CLI host package (ao) under %USERPROFILE%\.ao\host and writes ao.cmd to %USERPROFILE%\.local\bin.
For a headless local QA boot, use an isolated AO_DATA_DIR and AO_RUN_FILE and run ao daemon. This installer does not register a service.

  -Bundle FILE     a local ao-host-windows-<arch>.zip built with frontend `npm run build:host`
  -Sha256 HEX      refuse the bundle unless its SHA-256 matches
  -NoPath          leave the user PATH alone

Environment (optional):
  AO_INSTALL_BIN_DIR   where ao.cmd goes (default: %USERPROFILE%\.local\bin)
"@ | Write-Host
	exit 0
}

$HomeDir = if ($env:USERPROFILE) { $env:USERPROFILE } else { $HOME }
if (-not $HomeDir) { throw "USERPROFILE is not set, so there is nowhere to install ao." }
$HomeDir = [IO.Path]::GetFullPath($HomeDir)
$HostRoot = Join-Path $HomeDir ".ao\host"
$BinDir = if ($env:AO_INSTALL_BIN_DIR) { $env:AO_INSTALL_BIN_DIR } else { Join-Path $HomeDir ".local\bin" }
$binProvider = $null
$binDrive = $null
$BinDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($BinDir, [ref]$binProvider, [ref]$binDrive)
if ($binProvider.Name -ne "FileSystem") { throw "AO_INSTALL_BIN_DIR must name a filesystem directory" }
$BinDir = [IO.Path]::GetFullPath($BinDir)
$Current = Join-Path $HostRoot "current"
$Marker = "rem Orchestrator CLI (written by install.ps1; safe to delete)"

function Say([string]$Message) { Write-Host "==> $Message" }
function Die([string]$Message) { Write-Host "error: $Message" -ForegroundColor Red; exit 1 }

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
	"AMD64" { "x64" }
	"ARM64" { "arm64" }
	default {
		if ($env:PROCESSOR_ARCHITEW6432 -eq "AMD64") { "x64" }
		elseif ($env:PROCESSOR_ARCHITEW6432 -eq "ARM64") { "arm64" }
		else { Die "unsupported CPU: $($env:PROCESSOR_ARCHITECTURE) (supported: x64 and arm64)" }
	}
}
$asset = "ao-host-windows-$arch.zip"

function Get-Sha256([string]$Path) {
	(Get-FileHash -Path $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

# Never follow an existing reparse point when preparing installer-owned state.
function Assert-PlainDirectory([string]$Path) {
	# GetAttributes observes the reparse object itself, including a dangling
	# junction, rather than resolving its target. Access failures fail closed.
	try { $attributes = [IO.File]::GetAttributes($Path) }
	catch [System.IO.FileNotFoundException] { return }
	catch [System.IO.DirectoryNotFoundException] { return }
	if (-not ($attributes -band [IO.FileAttributes]::Directory) -or ($attributes -band [IO.FileAttributes]::ReparsePoint)) {
		throw "refusing non-directory or reparse point: $Path"
	}
}
function Assert-PlainDirectoryChain([string]$Path) {
	# Check root-first, even when the final directory is absent. Otherwise an
	# existing ancestor junction can redirect the first directory creation.
	$chain = @()
	$full = [IO.Path]::GetFullPath($Path)
	while ($full) {
		$chain = @($full) + $chain
		$parent = [IO.Directory]::GetParent($full)
		if (-not $parent) { break }
		$full = $parent.FullName
	}
	foreach ($directory in $chain) { Assert-PlainDirectory $directory }
}
function Get-OwnedCurrentTarget {
	$item = Get-Item -LiteralPath $Current -Force -ErrorAction SilentlyContinue
	if (-not $item) { return }
	if (-not $item.PSIsContainer -or $item.LinkType -ne "Junction") {
		throw "refusing a current path that is not an installer junction: $Current"
	}
	$target = if ($item.PSObject.Properties["LinkTarget"]) { $item.LinkTarget } else { $item.Target }
	if (@($target).Count -ne 1 -or -not [IO.Path]::IsPathRooted([string]$target)) { throw "invalid current junction target" }
	$full = [IO.Path]::GetFullPath([string]$target).TrimEnd("\")
	$releases = [IO.Path]::GetFullPath((Join-Path $HostRoot "releases")).TrimEnd("\")
	if ([IO.Path]::GetDirectoryName($full) -ine $releases) { throw "current junction points outside installer releases" }
	Assert-PlainDirectoryChain (Join-Path $full "resources\daemon")
	$binary = Get-Item -LiteralPath (Join-Path $full "resources\daemon\ao.exe") -Force -ErrorAction SilentlyContinue
	if (-not $binary -or $binary.PSIsContainer -or ($binary.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw "current junction target is not an installed release" }
	return $full
}

# Validate both installer destinations before creating either one.
Assert-PlainDirectoryChain (Join-Path $HostRoot "releases")
Assert-PlainDirectoryChain $BinDir
New-Item -ItemType Directory -Force -Path $HostRoot | Out-Null
# Keep the lock file: removing it after release could race another installer.
$lockPath = Join-Path $HostRoot ".install.lock"
$lockItem = Get-Item -LiteralPath $lockPath -Force -ErrorAction SilentlyContinue
if ($lockItem -and ($lockItem.PSIsContainer -or ($lockItem.Attributes -band [IO.FileAttributes]::ReparsePoint))) { throw "invalid installer lock path" }
$lock = [IO.File]::Open($lockPath, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
$stage = Join-Path $HostRoot (".install." + [Guid]::NewGuid().ToString("N"))
$launcherStage = $null
$launcherBackup = $null
$keepStage = $false
$keepLauncherBackup = $false

try {
	$previousTarget = Get-OwnedCurrentTarget
	New-Item -ItemType Directory -Path $stage | Out-Null
	$archive = Join-Path $stage $asset
	if (-not (Test-Path $Bundle)) { Die "bundle not found: $Bundle" }
	if ($Sha256 -notmatch "^[0-9a-fA-F]{64}$") { Die "-Sha256 must be a 64-character hex digest" }
	Copy-Item $Bundle $archive
	Say "Installing local bundle $Bundle for windows-$arch"

	$actual = Get-Sha256 $archive
	if ($actual -ne $Sha256.ToLowerInvariant()) {
		Die "SHA-256 mismatch for $asset (expected $($Sha256.ToLowerInvariant()), got $actual)"
	}
	Say "Checksum OK ($actual)"

	$unpacked = Join-Path $stage "unpacked"
	Expand-Archive -Path $archive -DestinationPath $unpacked -Force
	$resources = Join-Path $unpacked "resources"
	foreach ($required in @("daemon\ao.exe", "acp-runtime\node\node.exe", "acp-runtime\node_modules\@agentclientprotocol\claude-agent-acp\dist\index.js")) {
		if (-not (Test-Path (Join-Path $resources $required))) { Die "the package is incomplete: resources\$required is missing" }
	}
	$daemon = Join-Path $resources "daemon\ao.exe"
	# "ao version" emits best-effort CLI telemetry on the discovered daemon.
	# Never let package validation reach an existing installation or real profile.
	$probeEnv = @{
		AO_RUN_FILE = (Join-Path $stage "probe-running.json")
		AO_DATA_DIR = (Join-Path $stage "probe-data")
		AO_TELEMETRY_EVENTS = "off"
		AO_TELEMETRY_METRICS = "off"
		AO_TELEMETRY_REMOTE = "off"
	}
	$oldProbeEnv = @{}
	try {
		foreach ($name in $probeEnv.Keys) {
			$oldProbeEnv[$name] = [Environment]::GetEnvironmentVariable($name, "Process")
			[Environment]::SetEnvironmentVariable($name, $probeEnv[$name], "Process")
		}
		$reported = (& $daemon version) -split "\s+"
		$versionExit = $LASTEXITCODE
	}
	finally {
		foreach ($name in $oldProbeEnv.Keys) {
			[Environment]::SetEnvironmentVariable($name, $oldProbeEnv[$name], "Process")
		}
	}
	if ($versionExit -ne 0 -or -not $reported -or -not $reported[0] -or $reported[0] -notmatch "^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$") {
		Die "the bundled ao.exe did not report a valid version"
	}
	$newVersion = $reported[0]
	& (Join-Path $resources "acp-runtime\node\node.exe") --version | Out-Null
	if ($LASTEXITCODE -ne 0) { Die "the packaged Node runtime did not start (exit $LASTEXITCODE)" }

	# A foreign launcher is refused before anything active changes.
	$launcher = Join-Path $BinDir "ao.cmd"
	$oldLauncher = Get-Item -LiteralPath $launcher -Force -ErrorAction SilentlyContinue
	if ($oldLauncher -and ($oldLauncher.PSIsContainer -or ($oldLauncher.Attributes -band [IO.FileAttributes]::ReparsePoint) -or -not (Select-String -LiteralPath $launcher -SimpleMatch $Marker -Quiet))) {
		Die "$launcher exists and was not written by install.ps1; move it away first"
	}

	if ($previousTarget -and -not $oldLauncher) { Die "current exists without an installer-owned launcher; refusing automatic replacement" }

	Assert-PlainDirectoryChain (Join-Path $HostRoot "releases")
	# Every install gets its own release folder, so a same-version reinstall keeps
	# the running installation until its replacement is complete.
	$release = Join-Path $HostRoot "releases\$newVersion"
	$copy = 1
	while (Get-Item -LiteralPath $release -Force -ErrorAction SilentlyContinue) {
		$copy++
		$release = Join-Path $HostRoot "releases\$newVersion-$copy"
	}
	New-Item -ItemType Directory -Path $release | Out-Null
	Move-Item $resources (Join-Path $release "resources")

	# Prepare a unique same-volume launcher file before touching current.
	Assert-PlainDirectoryChain $BinDir
	New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
	$launcherStage = Join-Path $BinDir (".ao.cmd." + [Guid]::NewGuid().ToString("N") + ".new")
	# cmd expands %NAME% inside the launcher, and the OEM code page is what it reads.
	$exe = (Join-Path $Current "resources\daemon\ao.exe").Replace("%", "%%")
	$encoding = [System.Text.Encoding]::GetEncoding([System.Globalization.CultureInfo]::CurrentCulture.TextInfo.OEMCodePage)
	[System.IO.File]::WriteAllLines($launcherStage, @("@echo off", $Marker, "`"$exe`" %*"), $encoding)
	$launcherHash = Get-Sha256 $launcherStage
	$oldLauncherHash = $null
	if ($oldLauncher) {
		$launcherBackup = Join-Path $BinDir (".ao.cmd." + [Guid]::NewGuid().ToString("N") + ".backup")
		[IO.File]::Copy($launcher, $launcherBackup, $false)
		$oldLauncherHash = Get-Sha256 $launcherBackup
	}

	# Both junctions are in this install's unique stage, never a shared path.
	$next = Join-Path $stage "current.new"
	$old = Join-Path $stage "current.previous"
	$previousMoved = $false
	$newMoved = $false
	$launcherAttempted = $false
	try {
		Assert-PlainDirectoryChain (Join-Path $HostRoot "releases")
		Assert-PlainDirectoryChain $BinDir
		New-Item -ItemType Junction -Path $next -Target $release | Out-Null
		if ((Get-OwnedCurrentTarget) -ine $previousTarget) { throw "current changed during installation" }
		if ($previousTarget) {
			[IO.Directory]::Move($Current, $old)
			$previousMoved = $true
		}
		# Test seam for the actual activation boundary.
		if ($env:AO_INSTALL_TEST_FAIL_ACTIVATION) { throw "forced activation failure (AO_INSTALL_TEST_FAIL_ACTIVATION)" }
		[IO.Directory]::Move($next, $Current)
		$newMoved = $true
		# Publish the complete launcher atomically, on the same volume.
		$launcherAttempted = $true
		if ($oldLauncher) {
			if ((Get-Sha256 $launcher) -ne $oldLauncherHash) { throw "launcher changed during installation" }
			[IO.File]::Replace($launcherStage, $launcher, [NullString]::Value)
		} else {
			[IO.File]::Move($launcherStage, $launcher)
		}
	}
	catch {
		try {
			if ($newMoved) {
				if ((Get-OwnedCurrentTarget) -ine ([IO.Path]::GetFullPath($release))) { throw "current changed before rollback" }
				[IO.Directory]::Delete($Current)
			}
			if ($previousMoved) { [IO.Directory]::Move($old, $Current) }
		}
		catch {
			$keepStage = $true
			$keepLauncherBackup = $true
			throw "installation failed and could not restore current; prior state preserved in $stage (launcher backup: $launcherBackup) : $_"
		}
		if ($launcherAttempted) {
			try {
				$actualLauncher = Get-Item -LiteralPath $launcher -Force -ErrorAction SilentlyContinue
				if ($actualLauncher -and ($actualLauncher.PSIsContainer -or ($actualLauncher.Attributes -band [IO.FileAttributes]::ReparsePoint))) { throw "launcher is no longer an ordinary file" }
				$actualHash = if ($actualLauncher) { Get-Sha256 $launcher } else { $null }
				if ($oldLauncher -and $actualHash -ne $oldLauncherHash) {
					if (-not $actualLauncher) { [IO.File]::Move($launcherBackup, $launcher) }
					elseif ($actualHash -eq $launcherHash) { [IO.File]::Replace($launcherBackup, $launcher, [NullString]::Value) }
					else { throw "launcher changed outside installer" }
				}
				elseif (-not $oldLauncher -and $actualLauncher) {
					if ($actualHash -ne $launcherHash) { throw "foreign launcher appeared" }
					[IO.File]::Delete($launcher)
				}
			}
			catch {
				$keepLauncherBackup = $true
				throw "installation failed; current restored, launcher recovery requires attention (backup: $launcherBackup) : $_"
			}
		}
		throw
	}
	finally {
		# Directory.Delete without recursion unlinks only our own junctions.
		# Never recursively remove a stage still containing a recovery junction.
		foreach ($link in @($next, $old)) {
			$item = Get-Item -LiteralPath $link -Force -ErrorAction SilentlyContinue
			if ($item -and -not $keepStage) {
				if ($item.LinkType -ne "Junction") { $keepStage = $true }
				else {
					try { [IO.Directory]::Delete($link) }
					catch { $keepStage = $true; Write-Warning "installer cleanup deferred: $stage" }
				}
			}
		}
	}

	# Read the raw user PATH: GetEnvironmentVariable expands %VAR% entries, and
	# writing them back would freeze them.
	$onPath = $false
	if (-not $NoPath) {
		try {
			$userPath = ""
			$key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment", $false)
			if ($key) {
				$userPath = [string]$key.GetValue("Path", "", [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
				$key.Close()
			}
			$onPath = $false
			if ($userPath) { $onPath = ($userPath.Split(";") | Where-Object { $_.TrimEnd("\") -ieq $BinDir.TrimEnd("\") }).Count -gt 0 }
			if (-not $onPath) {
				$joined = if ($userPath) { $userPath.TrimEnd(";") + ";" + $BinDir } else { $BinDir }
				$write = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey("Environment", $true)
				# ExpandString keeps entries such as %JAVA_HOME%\bin expandable.
				$write.SetValue("Path", $joined, [Microsoft.Win32.RegistryValueKind]::ExpandString)
				$write.Close()
				$env:Path = $env:Path + ";" + $BinDir
				Say "Added $BinDir to your user PATH (open a new terminal to use it)"
			}
			elseif (-not $onPath) {
				Say "$BinDir is not on your PATH; add it to run ao from anywhere"
			}
		}
		catch {
			Write-Warning "Orchestrator was installed but updating the user PATH failed. Use the launcher directly: $launcher. $_"
			$onPath = $false
		}
	}

	Say "Installed Orchestrator $newVersion in $release"
	if ($onPath) { Say "Next: ao daemon (foreground; no service registration)" } else { Say "Next: `"$launcher`" daemon (foreground; no service registration)" }
}
finally {
	try {
		if ($launcherStage -and (Test-Path -LiteralPath $launcherStage)) { Remove-Item -LiteralPath $launcherStage -Force -ErrorAction SilentlyContinue }
		if (-not $keepLauncherBackup -and $launcherBackup -and (Test-Path -LiteralPath $launcherBackup)) { Remove-Item -LiteralPath $launcherBackup -Force -ErrorAction SilentlyContinue }
		if (-not $keepStage -and (Test-Path -LiteralPath $stage)) { Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue }
	}
	finally { $lock.Dispose() }
}
