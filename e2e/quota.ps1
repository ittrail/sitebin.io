# Sitebin Enterprise -- a storage limit the file system keeps, E2E against the
# real enterprise image: the instance's data on an ext4 of its own with
# project quotas, `sitebin agent` beside it, and a container project whose app
# tries to get past its limit.
#
#   powershell -File e2e\quota.ps1 [-Image sitebin:dev-ee] [-Port 8197] [-Keep]
#
# It makes a 4 GB disk image in a Docker volume, attaches it as a loop device
# (a privileged helper container) and writes about 2 GB to it. It pulls
# alpine-node-22 on the first run.
param([string]$Image = "sitebin:dev-ee", [int]$Port = 8197, [switch]$Keep)

$ErrorActionPreference = "Continue"
$base = "sitebin.localtest.me"; $origin = "http://${base}:$Port"
$name = "sitebin-quota-e2e"; $agent = "sitebin-quota-agent"; $loop = "sitebin-quota-loop"
$vol = "sitebin-quota-e2e"; $img = "sitebin-quota-img"; $sock = "sitebin-quota-sock"
$work = Join-Path $PSScriptRoot ".work"; New-Item -ItemType Directory -Force $work | Out-Null
$workDocker = ($work -replace '\\', '/')
$ExpectedAssertions = 18
$script:pass = 0; $script:fail = 0; $site = $null
function Assert([string]$n, $c, [string]$d = "") {
    if ($null -ne $c -and [bool]$c) { $script:pass++; Write-Host "  ok   $n" -ForegroundColor Green }
    else { $script:fail++; Write-Host "  FAIL $n  $d" -ForegroundColor Red }
}
function Req([string]$method, [string]$url, [string[]]$extra = @()) {
    $f = Join-Path $work "qt.tmp"; Remove-Item $f -ErrorAction SilentlyContinue
    $a = @("-s", "-X", $method, "-o", $f, "-w", "%{http_code}", "--max-time", "170") + $extra + @($url)
    $code = & curl.exe @a
    $body = ""; if (Test-Path $f) { $body = [IO.File]::ReadAllText($f) }
    return @{ code = [int]$code; body = $body }
}
# Only what this run made: its own names, and the objects of its own site.
function Cleanup {
    docker rm -f $name $agent 2>$null | Out-Null
    if ($site) {
        $l = "label=io.sitebin.site=$($site.id)"
        $ids = docker ps -aq --filter $l; if ($ids) { docker rm -f $ids 2>$null | Out-Null }
        $nets = docker network ls -q --filter $l; if ($nets) { docker network rm $nets 2>$null | Out-Null }
    }
    docker volume rm $vol 2>$null | Out-Null
    docker exec $loop sh -c 'losetup -d $(cat /img/dev)' 2>$null | Out-Null
    docker rm -f $loop 2>$null | Out-Null
    docker volume rm $img $sock 2>$null | Out-Null
}
function WaitRunning([int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds)
    while ((Get-Date) -lt $deadline) {
        $r = Req "GET" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw")
        if ($r.code -eq 200) { $s = $r.body | ConvertFrom-Json; if ($s.container.status -in "running", "error") { return $s } }
        Start-Sleep -Seconds 2
    }
    return $null
}
function WaitApp([int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds)
    while ((Get-Date) -lt $deadline) { if ((Req "GET" "$view/").body -eq "app up") { return $true }; Start-Sleep -Seconds 1 }
    return $false
}
function ServiceContainer { return (docker ps -aq --filter "label=io.sitebin.site=$($site.id)" | Select-Object -First 1) }

$tiers = '[{"id":"pro","label":"Pro","max_site_bytes":31457280,"max_files":5000,"max_sites":10,"max_expiry_days":0,"max_containers":3,"trusted":true}]'
[IO.File]::WriteAllText((Join-Path $work "qt-tiers.json"), $tiers)
$compose = "services:`n  app:`n    image: alpine-node-22`n    volumes: ['app:/app']`n    working_dir: /app`n    command: node server.js`n    http: 3000`n"
[IO.File]::WriteAllText((Join-Path $work "qt-compose.yaml"), $compose)
# /hold writes a file that it has deleted until the disk refuses, and keeps it
# open; /free closes it; /attr asks the kernel to take a file and a folder out
# of the project.
$server = @'
const fs = require('fs'), { spawnSync } = require('child_process');
let held;
const run = (...a) => { const r = spawnSync('chattr', a, { encoding: 'utf8' }); return `${a.join(' ')}: ${r.status} ${r.stderr.trim()}`; };
require('http').createServer((q, s) => {
  if (q.url === '/hold') {
    held = fs.openSync('/app/held', 'w'); fs.unlinkSync('/app/held');
    const b = Buffer.alloc(1 << 20, 1); let n = 0, why = 'none';
    try { while (n < 3500) { fs.writeSync(held, b); n++; } } catch (e) { why = e.errno === -122 ? 'EDQUOT' : e.code; } // Node has no name for it
    return s.end(JSON.stringify({ mb: n, why }));
  }
  if (q.url === '/free') { fs.closeSync(held); return s.end('freed'); }
  if (q.url === '/attr') {
    fs.writeFileSync('/app/f', 'x'); fs.mkdirSync('/app/d', { recursive: true });
    return s.end([run('-p', '0', '/app/f'), run('+d', '/app/f'), run('-P', '/app/d')].join('\n'));
  }
  s.end('app up');
}).listen(3000);
'@
[IO.File]::WriteAllText((Join-Path $work "qt-server.js"), $server)

Write-Host "== a disk with project quotas" -ForegroundColor Cyan
Cleanup
docker run -d --name $loop --privileged -v "${img}:/img" alpine:3 sleep 3600 | Out-Null
$dev = (docker exec $loop sh -c 'apk add -q e2fsprogs losetup && truncate -s 4G /img/disk && mkfs.ext4 -q -O quota,project /img/disk && losetup -f --show /img/disk | tee /img/dev' | Out-String).Trim()
Assert "a loop device holds the disk" ($dev -like "/dev/loop*") $dev
docker volume create $vol --opt type=ext4 --opt "device=$dev" --opt o=prjquota | Out-Null
docker run --rm --user 0 -v "${vol}:/data" --entrypoint sh $Image -c 'rmdir /data/lost+found; chown sitebin:sitebin /data' | Out-Null
Assert "it mounts with project quotas" ($LASTEXITCODE -eq 0)

docker run -d --name $agent --privileged --user 0 -v "${vol}:/host" -v "${sock}:/run/sitebin-agent" -v "/var/run/docker.sock:/var/run/docker.sock" `
    --entrypoint /usr/bin/sitebin $Image agent -data /host -source dir -dir /tmp -container $name -state /tmp/state | Out-Null
docker run -d --name $name -p "${Port}:80" -v "${vol}:/data" -v "${sock}:/run/sitebin-agent" -v "${workDocker}:/cfg:ro" `
    -v "/var/run/docker.sock:/var/run/docker.sock" --group-add 0 `
    -e "SITEBIN_BASE_DOMAIN=${base}:$Port" -e "SITEBIN_HTTP_ONLY=true" `
    -e "SITEBIN_ACCOUNT_MODE=tiers" -e "SITEBIN_DEFAULT_UI=classic" -e "SITEBIN_TIERS_FILE=/cfg/qt-tiers.json" -e "SITEBIN_DEFAULT_TIER=pro" `
    -e "SITEBIN_RATE_AUTH_PER_5MIN=500" -e "SITEBIN_CONTAINERS=docker" -e "SITEBIN_CONTAINER_QUOTA=on" `
    -e "SITEBIN_SNAPSHOTS_AGENT=/run/sitebin-agent/agent.sock" $Image | Out-Null
$up = $false
for ($i = 0; $i -lt 40; $i++) { Start-Sleep -Milliseconds 700; if ((Req "GET" "$origin/").code -in 200, 303) { $up = $true; break } }
Assert "instance and agent up" ($up -and (docker logs $agent 2>&1 | Out-String).Contains("sitebin agent up")) (docker logs $agent 2>&1 | Out-String)
if (-not $up) { docker logs $name; Cleanup; exit 1 }

$jar = Join-Path $work "qt.jar"; Remove-Item $jar -ErrorAction SilentlyContinue
Req "POST" "$origin/account/signup" @("-c", $jar, "--data-urlencode", "email=qt@example.com", "--data-urlencode", "password=password12345") | Out-Null
$r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "mode=container",
    "-F", "files=@$work\qt-compose.yaml;filename=sitebin-container-compose.yaml", "-F", "files=@$work\qt-server.js;filename=app/server.js")
Assert "container site created" ($r.code -eq 201) "got $($r.code): $($r.body)"
if ($r.code -ne 201) { Cleanup; exit 1 }
$site = $r.body | ConvertFrom-Json; $edit = ($site.edit_url -split "/e/")[1]; $pw = $site.edit_password
$view = "http://$($site.id).${base}:$Port"
$s = WaitRunning 300
Assert "project running" ($s -and $s.container.status -eq "running" -and (WaitApp 60)) "$($s.container.status) $($s.container.message)"
$c = ServiceContainer
$opts = docker inspect -f '{{json .HostConfig.SecurityOpt}}' $c | Out-String
Assert "its container has the profile" ($opts.Contains("seccomp=") -and $opts.Contains("no-new-privileges"))
Assert "the agent keeps the limit" (-not (docker logs $name 2>&1 | Out-String).Contains("does not keep a project's storage limit")) (docker logs $agent 2>&1 | Out-String)

$r = Req "GET" "$view/attr"
$refused = @($r.body -split "`n" | Where-Object { $_ -match "^\S+ .*/app/[fd]: \d+ chattr: .*Operation not permitted" }).Count
Assert "the app cannot take a file or a folder out of the project" ($refused -eq 3) $r.body
$r = Req "GET" "$view/hold"; $h = $null; try { $h = $r.body | ConvertFrom-Json } catch {}
Assert "a deleted file that is open stops at the limit" ($h -and $h.why -eq "EDQUOT" -and $h.mb -gt 1800 -and $h.mb -lt 2100) $r.body
$free = [int64](docker exec $agent sh -c "df -m /host | tail -1 | awk '{print `$4}'" | Out-String)
Assert "the disk has room left for the others" ($free -gt 1200) "$free MB"

# Sitebin's own writes at the limit.
$big = Join-Path $work "qt-3mb.bin"; [IO.File]::WriteAllBytes($big, (New-Object byte[] 3145728))
function Upload([string]$as) { return Req "POST" "$origin/api/sites/$edit/files" @("-H", "X-Edit-Password: $pw", "-F", "files=@$big;filename=$as") }
$r = Upload "app/late.bin"
Assert "an upload to the full site is refused as too large" ($r.code -eq 413) "got $($r.code): $($r.body)"
$r = Req "GET" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw")
Assert "the site still answers, and keeps its records" ($r.code -eq 200)
Assert "the app lets go" ((Req "GET" "$view/free").body -eq "freed")
$r = Upload "app/late.bin"
Assert "then the upload fits" ($r.code -eq 200) "got $($r.code): $($r.body)"
$r = Req "POST" "$origin/api/sites/$edit/files?atomic=true" @("-H", "X-Edit-Password: $pw", "-F", "files=@$big;filename=app/new/one.bin", "-F", "files=@$big;filename=app/two.bin")
Assert "an upload that is staged first fits too" ($r.code -eq 200) "got $($r.code): $($r.body)"

# Without the agent a project starts as before, and still with the profile.
docker stop -t 3 $agent | Out-Null
Req "POST" "$origin/api/sites/$edit/containers/restart" @("-H", "X-Edit-Password: $pw") | Out-Null
$again = $false
for ($i = 0; $i -lt 60; $i++) { Start-Sleep -Seconds 1; $n = ServiceContainer; if ($n -and $n -ne $c) { $again = $true; break } }
$s = WaitRunning 60
Assert "without the agent the project starts all the same" ($again -and $s.container.status -eq "running" -and (WaitApp 60)) "$($s.container.status) $($s.container.message)"
Assert "with the profile" ((docker inspect -f '{{json .HostConfig.SecurityOpt}}' (ServiceContainer) | Out-String).Contains("seccomp="))
Assert "and the log says that the limit is not kept" ((docker logs $name 2>&1 | Out-String).Contains("does not keep a project's storage limit"))

if ($Keep) { Write-Host "kept running: $origin (qt@example.com / password12345)" } else { Cleanup }
if ($script:pass + $script:fail -ne $ExpectedAssertions) { Write-Host "  FAIL $($script:pass + $script:fail) assertions ran, expected $ExpectedAssertions" -ForegroundColor Red; $script:fail++ }
Write-Host "$($script:pass) passed, $($script:fail) failed"
if ($script:fail -gt 0) { exit 1 }
