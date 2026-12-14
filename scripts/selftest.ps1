# Walks the app through its self-test (selftest_e2e.go) on Windows: as the
# system plays the video, and with the picture decoded by the app (KX_SOFT).
# Runners have no HEVC decoder, so there both end up the same way, the first
# by finding out. Reports, logs and screenshots go to selftest\.
$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")
$out = Join-Path (Get-Location) "selftest"
Remove-Item -Recurse -Force $out -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force $out | Out-Null
# windowsgui, as mygo build has it: a console would cover the window.
go build -tags e2e -ldflags "-H windowsgui" -o "$out\kaixinguo.exe" .
if ($LASTEXITCODE -ne 0) { exit 1 }

Add-Type -AssemblyName System.Windows.Forms, System.Drawing
function Save-Screen($path) {
    try {
        $b = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
        $bmp = New-Object System.Drawing.Bitmap $b.Width, $b.Height
        $g = [System.Drawing.Graphics]::FromImage($bmp)
        $g.CopyFromScreen($b.Location, [System.Drawing.Point]::Empty, $b.Size)
        $bmp.Save($path)
        $g.Dispose(); $bmp.Dispose()
    } catch { Write-Host "no screenshot: $_" }
}

$failed = 0
foreach ($name in "system", "soft") {
    $dir = Join-Path $out $name
    New-Item -ItemType Directory -Force $dir | Out-Null
    $env:KX_SELFTEST = $dir
    $env:KX_SOFT = if ($name -eq "soft") { "1" } else { "" }
    $p = Start-Process "$out\kaixinguo.exe" -PassThru `
        -RedirectStandardError "$dir\app.log" -RedirectStandardOutput "$dir\out.log"
    $null = $p.Handle # or ExitCode stays empty
    $n = 0
    while (-not $p.WaitForExit(4000)) {
        Save-Screen "$dir\screen-$n.png"
        if (++$n -gt 75) { $p.Kill(); Write-Host "$name took too long"; break }
    }
    $p.WaitForExit()
    Write-Host "== ${name}: $($p.ExitCode)"
    Get-Content "$dir\app.log"
    if ($p.ExitCode -ne 0) { $failed = 1 }
}
exit $failed
