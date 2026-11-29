$ErrorActionPreference = 'Stop'

# The Inno Setup uninstaller, found through the Apps & features entry it wrote.
# It removes the app, the keibidrop:// keys and the PATH entry, and leaves
# WinFsp in place.
[array]$key = Get-UninstallRegistryKey -SoftwareName 'KeibiDrop*'

if ($key.Count -eq 1) {
  $key | ForEach-Object {
    $packageArgs = @{
      packageName    = 'keibidrop'
      fileType       = 'exe'
      silentArgs     = '/VERYSILENT /SUPPRESSMSGBOXES /NORESTART'
      validExitCodes = @(0)
      file           = "$($_.UninstallString.Trim('"'))"
    }
    Uninstall-ChocolateyPackage @packageArgs
  }
} elseif ($key.Count -eq 0) {
  Write-Warning "KeibiDrop is not in Apps & features; nothing to uninstall."
} else {
  Write-Warning "$($key.Count) entries match KeibiDrop in Apps & features; uninstall it from there."
}

Write-Host "KeibiDrop uninstalled."
