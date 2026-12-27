# Sitebin Enterprise -- cluster mode E2E: three nodes in Docker (w, the
# writer; f, a serving follower; t, a follower switched off) behind HAProxy in
# TCP mode, with Pebble as the ACME CA and Mailpit for the operator's mail.
#
#   powershell -File e2e\cluster.ps1 [-Build] [-Keep] [-Long]
#       [-Image sitebin:cluster-ee] [-OldImage sitebin:cluster-ee-old]
#       [-BaseDomain sitebin.test] [-HttpPort 48080] [-HttpsPort 48443]
#       [-MailPort 48025] [-DindPort 23750] [-PublicNet 10.231.0]
#       [-ClusterNet 10.231.1] [-Until 29] [-From 1]
#       [-ReleasedImage ghcr.io/ittrail/sitebin.io:1.3.0-ee@sha256:...]
#
# e2e/cluster/README.md says what each step proves, which ports it takes and
# which images it pins. A run takes about 2 hours, about 2 h 20 with -Build
# (two image builds). -Until N stops after step N (with -Keep the cluster
# stays up), and -From N continues a kept run at step N.
#
# Everything runs on a Docker engine of its own: one Docker-in-Docker
# container, sbc-dind, is all the script makes on this host's engine, and
# removing it removes the cluster, its container projects, networks and
# volumes with it.
param(
    [string]$Image = "sitebin:cluster-ee",
    [string]$OldImage = "sitebin:cluster-ee-old",
    [string]$ReleasedImage = "ghcr.io/ittrail/sitebin.io:1.3.0-ee@sha256:8421b51781590f7d87011f7f99bce2ddf8c114e98226803090ce3ae211f981e7",
    [switch]$Build,
    [switch]$Keep,
    [switch]$Long,
    [string]$BaseDomain = "sitebin.test",
    [int]$HttpPort = 48080,
    [int]$HttpsPort = 48443,
    [int]$MailPort = 48025,
    [int]$DindPort = 23750,
    [string]$PublicNet = "10.231.0",
    [string]$ClusterNet = "10.231.1",
    [int]$Until = 33,
    [int]$From = 1
)

$ErrorActionPreference = "Continue"
# Numbers print and parse the same on every host: 10.5 s, never 10,5 s.
[Threading.Thread]::CurrentThread.CurrentCulture = [Globalization.CultureInfo]::InvariantCulture

# ---- pinned images (tag and digest; e2e/cluster/README.md lists the same) ----
$Pebble = "ghcr.io/letsencrypt/pebble:2.10.3@sha256:0c81f05db371f436c97fb894bd6d2ab8fc9c8e2ce40f8bef8a8e15941bcd75ef"
$Challtestsrv = "ghcr.io/letsencrypt/pebble-challtestsrv:2.10.3@sha256:0152c8cb506e2ecba2900ed47d23932e27e3e6575a7d2c8ef93c7719ee3dea4c"
$HAProxy = "haproxy:3.2-alpine@sha256:6e68cf7542cc9e23f052ce6bf95af9d3373685fe1f766caa58a6620188f34099"
$Curl = "curlimages/curl:8.23.0@sha256:3fb7e13e5d179a845c97d78204f3f1064d1907037f26a3ebf91710571151fd93"
$Mailpit = "axllent/mailpit:v1.34.1@sha256:1c0beb8db617aa61841cfcbb166529a6c246f606059038e3b0bf08d609fbfb3d"
$Dind = "docker:29.1.3-dind@sha256:173f284a4299164772a90f52b373e73e087583c0963f1334c9995f190ef6f3f5"

$base = $BaseDomain
$repo = Split-Path $PSScriptRoot -Parent
$cfgSrc = Join-Path $PSScriptRoot "cluster"
$work = Join-Path $PSScriptRoot ".work\cluster"
$cfg = Join-Path $work "cfg"
New-Item -ItemType Directory -Force $work, $cfg | Out-Null
# The inner engine (sbc-dind) sees the work folder at /e2e/work and this
# folder's configuration at /e2e/cluster; bind mounts name those paths.
$workHost = ($work -replace '\\', '/')
$cfgSrcHost = ($cfgSrc -replace '\\', '/')
$workD = "/e2e/work"
$cfgD = "/e2e/work/cfg"
$cfgSrcD = "/e2e/cluster"
$bundle = Join-Path $work "bundle.pem"
$stateFile = Join-Path $work "state.json"
$envFile = Join-Path $work "node.env"
$Password = "cluster-e2e-password"
$Admin = "admin@example.test"
$User = "user@example.test"
$Gone = "gone@example.test"
$fx = Join-Path $PSScriptRoot "fixtures\containers"

$Nodes = [ordered]@{
    w = @{ c = "sbc-w"; http = 18080; https = 18443; health = 17444; pub = "$PublicNet.21"; clu = "$ClusterNet.21" }
    f = @{ c = "sbc-f"; http = 28080; https = 28443; health = 27444; pub = "$PublicNet.22"; clu = "$ClusterNet.22" }
    t = @{ c = "sbc-t"; http = 38080; https = 38443; health = 37444; pub = "$PublicNet.23"; clu = "$ClusterNet.23" }
    x = @{ c = "sbc-x"; http = 0; https = 0; health = 0; pub = "$PublicNet.24"; clu = "$ClusterNet.24" }
    y = @{ c = "sbc-y"; http = 0; https = 0; health = 0; pub = "$PublicNet.25"; clu = "$ClusterNet.25" }
}
$Three = @("w", "f", "t")
$Volumes = @("sbc-host", "sbc-sock-w", "sbc-sock-f", "sbc-sock-t", "sbc-sock-x", "sbc-sock-y", "sbc-backups")

# ---------------------------------------------------------------- helpers ----

$script:pass = 0; $script:fail = 0
$script:results = New-Object System.Collections.ArrayList
$script:measured = [ordered]@{}
# lastReq: the last request since the previous Assert, with curl's exit code
# when curl failed; an Assert without a detail of its own names it.
$script:lastReq = ""
$script:stepRows = [ordered]@{}
function Assert([string]$n, [bool]$c, [string]$d = "") {
    if (-not $d -and $script:lastReq) { $d = "(last request: $($script:lastReq))" }
    if ($c) { $script:pass++; Write-Host "  ok   $n" -ForegroundColor Green; [void]$script:results.Add("ok   $n") }
    else { $script:fail++; Write-Host "  FAIL $n  $d" -ForegroundColor Red; [void]$script:results.Add("FAIL $n  $d") }
    $script:lastReq = ""
}
function Measure-Note([string]$k, [string]$v) {
    $script:measured[$k] = $v
    Write-Host "  ..   ${k}: $v" -ForegroundColor Cyan
}
function Say([string]$m) { Write-Host "   ($m)" -ForegroundColor DarkGray }

# Out runs a native command and answers its output, stdout and stderr, as one
# string; $LASTEXITCODE stays the command's.
function Out([scriptblock]$cmd) {
    $o = & $cmd 2>&1 | ForEach-Object { "$_" }
    return (($o -join "`n").Trim())
}
# HostDocker runs docker against this host's engine, not the cluster's own.
function HostDocker([string[]]$a) {
    $saved = $env:DOCKER_HOST
    Remove-Item Env:DOCKER_HOST -ErrorAction SilentlyContinue
    try { $o = & docker @a 2>&1 | ForEach-Object { "$_" } } finally { if ($saved) { $env:DOCKER_HOST = $saved } }
    return (($o -join "`n").Trim())
}
function RemoveEngine { HostDocker @("rm", "-f", "-v", "sbc-dind") | Out-Null }
function Dx([string]$c, [string]$sh) { return (Out { docker exec $c sh -c $sh }) }
function ClusterCli([string]$n, [string[]]$a) {
    $o = Out { docker exec $Nodes[$n].c sitebin cluster @a }
    return @{ code = $LASTEXITCODE; out = $o }
}
# ClusterCliOnce runs a cluster command of a node that does not run, in a
# container of its own with the node's settings and volumes, as `docker compose
# run --rm` does.
function ClusterCliOnce([string]$n, [string[]]$a) {
    $c = $Nodes[$n].c
    Out { docker stop $c } | Out-Null
    $i = (Out { docker inspect $c }) | ConvertFrom-Json
    $envFile = Join-Path $work "once.env"
    [IO.File]::WriteAllLines($envFile, [string[]]$i[0].Config.Env)
    $x = @("run", "--rm", "--volumes-from", $c, "--network", "sbc-cluster", "--env-file", $envFile)
    foreach ($g in @($i[0].HostConfig.GroupAdd)) { if ($g) { $x += @("--group-add", $g) } }
    $x += @($i[0].Config.Image, "cluster") + $a
    $o = Out { docker @x }
    $code = $LASTEXITCODE
    Remove-Item $envFile -ErrorAction SilentlyContinue
    return @{ code = $code; out = $o }
}
function Role([string]$n) {
    $r = ClusterCli $n @("role")
    if ($r.code -ne 0) { return "" }
    return $r.out
}
function Status([string]$n) {
    $r = ClusterCli $n @("status", "--json")
    try { return ($r.out | ConvertFrom-Json) } catch { return $null }
}
function WriterNode {
    foreach ($n in $Three) { if ((Role $n) -eq "writer") { return $n } }
    return ""
}
function Running([string]$c) { return ((Out { docker inspect -f '{{.State.Running}}' $c }) -eq "true") }

function WaitUntil([int]$seconds, [scriptblock]$cond, [int]$everyMs = 1000) {
    $deadline = (Get-Date).AddSeconds($seconds)
    while ($true) {
        if (& $cond) { return $true }
        if ((Get-Date) -ge $deadline) { return $false }
        Start-Sleep -Milliseconds $everyMs
    }
}

# PortOf: the host port of a target (lb for HAProxy, or a node) for the URL's
# scheme. Every request names the real host; --connect-to sends it to the
# published port, so Host and SNI are what a visitor's would be.
function PortOf([string]$via, [string]$url) {
    $https = $url.StartsWith("https://")
    if ($via -eq "lb") { if ($https) { return $HttpsPort } else { return $HttpPort } }
    if ($https) { return $Nodes[$via].https } else { return $Nodes[$via].http }
}
function Req([string]$m, [string]$url, [string[]]$x = @(), [string]$via = "lb", [int]$max = 120) {
    $bf = Join-Path $work "rb.tmp"; $hf = Join-Path $work "rh.tmp"
    Remove-Item $bf, $hf -ErrorAction SilentlyContinue
    $port = PortOf $via $url
    $a = @("-s", "-X", $m, "-o", $bf, "-D", $hf, "-w", "%{http_code}", "--max-time", "$max",
        "--cacert", $bundle, "--ssl-no-revoke", "--connect-to", "::127.0.0.1:$port") + $x + @($url)
    $code = & curl.exe @a
    $exit = $LASTEXITCODE
    $body = ""; if (Test-Path $bf) { $body = [IO.File]::ReadAllText($bf) }
    $hdr = ""; if (Test-Path $hf) { $hdr = [IO.File]::ReadAllText($hf) }
    $c = 0; [int]::TryParse("$code", [ref]$c) | Out-Null
    $r = @{ code = $c; body = $body; headers = $hdr; exit = $exit }
    $script:lastReq = "$m $url answered $(Got $r)"
    return $r
}
# Got: a request's status for an Assert's detail, with curl's exit code when
# curl failed (the status is then 0): 7 the connection was refused, 28 the
# time ran out, 35 the TLS handshake failed, 52 or 56 the connection closed.
function Got($r) {
    if ($r.exit) { return "$($r.code) (curl exit $($r.exit))" }
    return "$($r.code)"
}
function JsonArg([string]$json) {
    $p = Join-Path $work ("j" + (Get-Random) + ".json"); [IO.File]::WriteAllText($p, $json); return "@$p"
}
function Health([string]$n, [string]$path = "/serve") {
    $c = & curl.exe -s -o NUL -w "%{http_code}" --max-time 5 "http://127.0.0.1:$($Nodes[$n].health)$path"
    $v = 0; [int]::TryParse("$c", [ref]$v) | Out-Null
    return $v
}
function HaState([string]$srv) {
    $l = Dx "sbc-haproxy" "sh /work/hastat.sh"
    foreach ($line in ($l -split "`n")) {
        $p = $line.Trim().Split(",")
        if ($p.Count -ge 3 -and $p[0] -eq "sitebin_https" -and $p[1] -eq $srv) { return $p[2] }
    }
    return ""
}
function HaCmd([string]$cmd) { return (Dx "sbc-haproxy" "sh /work/hacmd.sh $cmd") }
# HaAbnormal: HAProxy's log lines for connections that ended abnormally since
# a time (its config logs only those), with their termination state and
# retries; at most five, for an Assert's detail. CD (the client closed during
# the transfer) is how curl ends every connection, so it is left out.
function HaAbnormal([string]$since) {
    $lines = @((Out { docker logs --since $since sbc-haproxy }) -split "`n" | Where-Object { $_ -match '^\S+:\d+ \[' -and $_ -notmatch ' CD ' })
    if ($lines.Count -eq 0) { return "no abnormal connection logged" }
    return (($lines | Select-Object -First 5) -join " | ")
}
# Mails: the messages in Mailpit with this subject, always as an array (the
# leading comma keeps one message from unrolling into an object without a
# Count).
function Mails([string]$subject) {
    try { $m = Invoke-RestMethod -Uri "http://127.0.0.1:$MailPort/api/v1/messages?limit=500" -TimeoutSec 10 } catch { return , @() }
    return , @($m.messages | Where-Object { $_.Subject -eq $subject })
}
function Helper([string]$sh) { return (Dx "sbc-helper" $sh) }
# Serial: the serial of the certificate node n serves for a name (empty
# without a handshake) and the HTTP status, from inside the public network.
function Serial([string]$n, [string]$name) {
    $r = @{ serial = ""; code = ""; issuer = "" }
    foreach ($line in ((Helper "sh /work/serial.sh sbc-$n $name") -split "`n")) {
        if ($line -match '^serial=(.*)$') { $r.serial = $Matches[1].Trim() }
        if ($line -match '^issuer=(.*)$') { $r.issuer = $Matches[1].Trim() }
        if ($line -match '^code=(.*)$') { $r.code = $Matches[1].Trim() }
    }
    return $r
}

# Tree: a sorted list of every file's sha256 below a folder of a node's data,
# or "absent". Of all sites together, a container site's database is left out:
# the writer writes to it, and the others hold a replica of it elsewhere.
function Tree([string]$n, [string]$rel) {
    return (Dx $Nodes[$n].c "if [ -d /data/$rel ]; then cd /data/$rel && find . -path './*/files/db' -prune -o -type f -exec sha256sum {} + | LC_ALL=C sort -k2; else echo absent; fi")
}
function WaitEqual([string[]]$rels, [int]$seconds = 30, [string[]]$on = $Three) {
    $script:lastDiff = ""
    $ok = WaitUntil $seconds {
        $script:lastDiff = ""
        $ref = $on[0]
        foreach ($rel in $rels) {
            $a = Tree $ref $rel
            foreach ($n in $on[1..($on.Count - 1)]) {
                $b = Tree $n $rel
                if ($a -ne $b) { $script:lastDiff = "$rel differs on $n from $ref"; return $false }
            }
        }
        return $true
    } 1000
    return $ok
}
function HasFile([string]$n, [string]$rel) { return ((Dx $Nodes[$n].c "[ -e /data/$rel ] && echo yes || echo no") -eq "yes") }

# ---- accounts and sites ----
function Jar([string]$who) { return (Join-Path $work "$who.jar") }
function SignUp([string]$email, [string]$who) {
    $j = Jar $who; Remove-Item $j -ErrorAction SilentlyContinue
    return (Req "POST" "https://$base/account/signup" @("-c", $j, "--data-urlencode", "email=$email", "--data-urlencode", "password=$Password"))
}
# SignIn renews a jar: a new instance secret (a node was removed) ends every
# session.
function SignIn([string]$email, [string]$who, [string]$via = "lb") {
    $j = Jar $who; Remove-Item $j -ErrorAction SilentlyContinue
    Req "POST" "https://$base/account/login" @("-c", $j, "--data-urlencode", "email=$email", "--data-urlencode", "password=$Password") $via | Out-Null
    return ((Csrf $who $via) -ne "")
}
function Csrf([string]$who, [string]$via = "lb") {
    $r = Req "GET" "https://$base/account/api/state" @("-b", (Jar $who)) $via
    try { return (($r.body | ConvertFrom-Json).account.csrf) } catch { return "" }
}
function FileArg([string]$name, [string]$text) {
    $p = Join-Path $work ("f" + (Get-Random) + "-" + ($name -replace '[/\\]', '_'))
    [IO.File]::WriteAllText($p, $text)
    return @("-F", "files=@$p;filename=$name")
}
# NewSite creates a site as an account (its cookie jar) from name=text pairs.
function NewSite([string]$who, [hashtable]$files, [string]$via = "lb", [string[]]$more = @()) {
    $x = @("-b", (Jar $who)) + $more
    foreach ($k in $files.Keys) { $x += (FileArg $k $files[$k]) }
    $r = Req "POST" "https://$base/api/sites" $x $via
    if ($r.code -ne 201) { return @{ ok = $false; code = $r.code; body = $r.body; exit = $r.exit } }
    $sx = $r.body | ConvertFrom-Json
    return @{ ok = $true; code = 201; id = $sx.id; edit = ($sx.edit_url -split "/e/")[1]; pw = $sx.edit_password; body = $r.body }
}
function Api($site, [string]$m, [string]$path, [string]$json = "", [string[]]$x = @(), [string]$via = "lb") {
    $a = @("-H", "X-Edit-Password: $($site.pw)") + $x
    if ($json) { $a += @("-H", "Content-Type: application/json", "--data", (JsonArg $json)) }
    return (Req $m "https://$base/api/sites/$($site.edit)$path" $a $via)
}
function Upload($site, [string]$name, [string]$text, [string]$via = "lb") {
    return (Api $site "POST" "/files" "" (FileArg $name $text) $via)
}
function View($site) { return "https://$($site.id).$base" }
$Browse = @("-H", "User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
    "-H", "Accept: text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", "-H", "Sec-Fetch-Dest: document",
    "-H", "Sec-Fetch-Mode: navigate", "-H", "Sec-Fetch-Site: none")

# ---- state that a later -From run needs ----
$S = @{}
function SaveState { ($S | ConvertTo-Json -Depth 6) | Set-Content -Encoding ascii $stateFile }
function LoadState {
    $o = Get-Content $stateFile -Raw | ConvertFrom-Json
    foreach ($p in $o.PSObject.Properties) {
        $v = $p.Value
        if ($v -is [System.Management.Automation.PSCustomObject]) {
            $h = @{}; foreach ($q in $v.PSObject.Properties) { $h[$q.Name] = $q.Value }; $v = $h
        }
        $S[$p.Name] = $v
    }
}

# ---- node lifecycle ----
function NodeArgs([string]$n, [string]$img, [string[]]$extraEnv) {
    $d = $Nodes[$n]
    $a = @("create", "--name", $d.c, "--network", "sbc-cluster", "--ip", $d.clu, "--network-alias", "cluster-$n",
        "--restart", "unless-stopped", "--stop-timeout", "150", "--env-file", $envFile,
        "-e", "SITEBIN_CLUSTER_NAME=$n", "-e", "SITEBIN_CLUSTER_ADDRESS=cluster-${n}:7443",
        "--mount", "type=volume,src=sbc-host,dst=/data,volume-subpath=$n",
        "-v", "sbc-sock-${n}:/run/sitebin-agent", "-v", "${cfgD}:/cfg:ro",
        "-v", "/var/run/docker.sock:/var/run/docker.sock", "--group-add", "$($S.sockGid)")
    if ($d.http) {
        $a += @("-p", "$($d.http):80", "-p", "$($d.https):443", "-p", "$($d.health):7444")
    }
    if ($n -eq "f") { $a += @("--sysctl", "net.ipv6.conf.all.disable_ipv6=1", "--sysctl", "net.ipv6.conf.lo.disable_ipv6=1") }
    foreach ($e in $extraEnv) { $a += @("-e", $e) }
    return ($a + @($img))
}
# The first digits of the SHA-256 of a node's instance secret, "" while its
# container is down.
function SecretSum([string]$n) {
    if ((Dx $Nodes[$n].c "sha256sum /data/.secret") -match "^([0-9a-f]{12})") { return $Matches[1] }
    return ""
}

# The same of its copy of the cluster's CA.
function CaSum([string]$n) {
    if ((Dx $Nodes[$n].c "sha256sum /data/cluster/ca/ca.crt") -match "^([0-9a-f]{12})") { return $Matches[1] }
    return ""
}
# Whether the state node n has on disk lists a node of that name.
function Lists([string]$n, [string]$name) {
    try { return @((Dx $Nodes[$n].c "cat /data/cluster/cluster.json" | ConvertFrom-Json).nodes | Where-Object { $_.name -eq $name }).Count -gt 0 } catch { return $true }
}

function StartNode([string]$n, [string]$img = $Image, [string[]]$extraEnv = @()) {
    $a = NodeArgs $n $img $extraEnv
    $o = Out { docker @a }
    if ($LASTEXITCODE -ne 0) { Write-Host "docker create $n failed: $o" -ForegroundColor Red; return $false }
    Out { docker network connect --ip $Nodes[$n].pub sbc-public $Nodes[$n].c } | Out-Null
    Out { docker start $Nodes[$n].c } | Out-Null
    return ($LASTEXITCODE -eq 0)
}
function NodeId([string]$n) {
    $sx = Status $n
    if ($sx) { return $sx.self }
    return ""
}
function Logs([string]$n, [string]$since = "") {
    if ($since) { return (Out { docker logs --since $since $Nodes[$n].c }) }
    return (Out { docker logs $Nodes[$n].c })
}
function Stamp { return (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ss.fffZ") }
function LogHas([string]$n, [string]$text, [string]$since) { return ((Logs $n $since).Contains($text)) }
# Whether node n, started at $since, cannot read what the writer serves: it
# says so with its first poll.
function OldFormat([string]$n, [string]$since) { return (WaitUntil 30 { LogHas $n "serving format is newer" $since }) }

# SwitchTo asks the writer to hand over to $to, again while it is refused as
# "still starting" or with changes not applied yet (both say to try again).
# Under Docker the CLI ends with the writer's process at done, so its exit
# code says nothing: the caller judges Role and the epoch.
# SwitchAgain: whether a switch was refused for a passing reason: the
# writer is still starting, writes have not calmed down, the target has not
# reported since the writer started, the writer's last poll of a target that
# was restarting failed, another node's last report still says so (until its
# next poll, within 10 s), the target still keeps an interrupted handover
# (for 30 s), or the third node is not back in rotation yet.
function SwitchAgain([string]$out) {
    foreach ($why in "this node is still starting; try again in a moment", "try again once writes calm down",
        "has not reported to this node yet", "last poll of", "reports that it cannot reach", "HANDOVER_BUSY",
        "no other node serves visitors") {
        if ($out.Contains($why)) { return $true }
    }
    return $false
}
# Promotable: whether the status on node n reports node m promotable.
function Promotable([string]$n, [string]$m) {
    $sx = Status $n
    if (-not $sx) { return $false }
    $row = @($sx.nodes | Where-Object { $_.name -eq $m })
    return ($row.Count -eq 1 -and $row[0].contact.currency -and $row[0].contact.currency.promotable -eq $true)
}
function SwitchTo([string]$writer, [string]$to, [int]$seconds = 120) {
    $deadline = (Get-Date).AddSeconds($seconds)
    while ($true) {
        $r = ClusterCli $writer @("switch", $to, "--serve")
        if (-not (SwitchAgain $r.out) -or (Get-Date) -ge $deadline) { return $r.out }
        Start-Sleep -Seconds 2
    }
}
function Epochs {
    $e = @{}
    foreach ($n in $Three) { $sx = Status $n; if ($sx) { $e[$n] = [int64]$sx.epoch } else { $e[$n] = -1 } }
    return $e
}
function Settled([string]$writer, [int64]$epoch) {
    foreach ($n in $Three) {
        $want = "follower"; if ($n -eq $writer) { $want = "writer" }
        if ((Role $n) -ne $want) { return $false }
        $sx = Status $n
        if (-not $sx -or [int64]$sx.epoch -ne $epoch) { return $false }
    }
    return $true
}
# The container project of a site: name -> the node id it is labelled with.
# Those of a node that is away (Aside) are not among them.
function Projects([string]$siteId) {
    $out = @{}
    $names = @((Out { docker ps -a --filter "name=^sb-$siteId-" --format "{{.Names}}" }) -split "`n" | Where-Object { $_ })
    foreach ($c in $names) {
        $j = Out { docker inspect --format "{{json .Config.Labels}}" $c }
        $state = Out { docker inspect --format "{{.State.Status}}" $c }
        try {
            $l = $j | ConvertFrom-Json
            # A follower's database replica is named after the site, too.
            if ($l.'io.sitebin.replica' -eq "true") { continue }
            $out[$c] = "$($l.'io.sitebin.node') $state"
        } catch { $out[$c] = "? $state" }
    }
    return $out
}
function ProjectOn([string]$siteId, [string]$nodeId) {
    $p = Projects $siteId
    if ($p.Count -eq 0) { return $false }
    foreach ($v in $p.Values) { if ($v -ne "$nodeId running") { return $false } }
    return $true
}
function Hold([string]$n, [string]$step) { Dx $Nodes[$n].c "printf '%s' $step > /data/cluster/node/test-hold" | Out-Null }
function Release([string]$n) { Dx $Nodes[$n].c ": > /data/cluster/node/test-hold" | Out-Null }

# ---- database replicas ----
# ReplicaContainers: the replica containers of a site, of one node if named.
function ReplicaContainers([string]$siteId, [string]$nodeId = "") {
    $a = @("ps", "-a", "--filter", "label=io.sitebin.replica=true", "--filter", "label=io.sitebin.site=$siteId")
    if ($nodeId) { $a += @("--filter", "label=io.sitebin.node=$nodeId") }
    $a += @("--format", "{{.Names}}")
    return @((Out { docker @a }) -split "`n" | Where-Object { $_ })
}
function ReplicaNetworks([string]$siteId) {
    return @((Out { docker network ls --filter label=io.sitebin.replica=true --filter "label=io.sitebin.site=$siteId" --format "{{.Name}}" }) -split "`n" | Where-Object { $_ })
}
# DbState: the state of the site's replica on node n, as the writer's status
# reports it; "" when nothing is reported.
function DbState([string]$siteId, [string]$n) {
    $w = WriterNode
    if (-not $w) { return "" }
    $sx = Status $w
    if (-not $sx) { return "" }
    $row = @($sx.nodes | Where-Object { $_.name -eq $n })
    if ($row.Count -ne 1) { return "" }
    $d = @($row[0].contact.currency.databases | Where-Object { $_.site -eq $siteId })
    if ($d.Count -eq 0) { return "" }
    return "$($d[0].state)"
}
function WaitReplicating([string]$siteId, [string[]]$on, [int]$seconds = 600) {
    return (WaitUntil $seconds {
        foreach ($n in $on) { if ((DbState $siteId $n) -ne "replicating") { return $false } }
        return $true
    } 3000)
}
# Clones: how many replicas of the site node n has made since a time, by its
# log.
function Clones([string]$n, [string]$siteId, [string]$since) {
    return @((Logs $n $since) -split "`n" | Where-Object { $_.Contains("a database has a replica") -and $_.Contains("site=$siteId") }).Count
}
# DbComplete: whether node n has the files a MySQL data folder cannot be
# without, and the table of the rows.
function DbComplete([string]$n, [string]$siteId) {
    $d = "/data/sites/$siteId/files/db"
    return ((Dx $Nodes[$n].c "[ -s $d/ibdata1 ] && [ -s $d/mysql.ibd ] && [ -s $d/appdb/e2e_rows.ibd ] && echo yes || echo no") -eq "yes")
}

# ---- the container site and its rows ----
function ContainerState($site, [string]$via = "lb") {
    $x = Api $site "GET" "" "" @() $via
    try { $c = ($x.body | ConvertFrom-Json).container; return @{ status = "$($c.status)"; message = "$($c.message)" } } catch { return @{ status = ""; message = "" } }
}
function WaitStatus($site, [string[]]$want, [int]$seconds = 900, [string]$via = "lb") {
    # The answer that ended the wait counts: a second one may meet a node that
    # has just started again.
    $script:cs = @{ status = ""; message = "" }
    WaitUntil $seconds { $script:cs = ContainerState $site $via; $want -contains $script:cs.status } 5000 | Out-Null
    return $script:cs
}
# NewContainerSite creates a container site from a compose file and the
# fixture's app files; $null when it was not created.
function NewContainerSite([string]$compose, [bool]$app = $true) {
    $p = Join-Path $work ("c" + (Get-Random) + ".yaml")
    [IO.File]::WriteAllText($p, $compose)
    $x = @("-b", (Jar "admin"), "-F", "mode=container", "-F", "files=@$p;filename=sitebin-container-compose.yaml")
    if ($app) {
        $x += @("-F", "files=@$fx\app\package.json;filename=app/package.json", "-F", "files=@$fx\app\server.js;filename=app/server.js")
    }
    $r = Req "POST" "https://$base/api/sites" $x "lb" 120
    if ($r.code -ne 201) { return $null }
    $sx = $r.body | ConvertFrom-Json
    return @{ ok = $true; id = $sx.id; edit = ($sx.edit_url -split "/e/")[1]; pw = $sx.edit_password }
}
function FixtureCompose { return [IO.File]::ReadAllText("$fx\sitebin-container-compose.yaml") }
# ComposeWithoutDb drops the database service, the last of the fixture, and
# the app's dependency on it.
function ComposeWithoutDb([string]$compose) {
    return (($compose -replace '(?m)^ +depends_on: \[db\]\r?\n', '') -replace '(?s)\r?\n  db:\r?\n.*$', "`n")
}
$OtherCompose = @'
services:
  web:
    image: alpine-node-22
    command: node -e "require('http').createServer((q,s)=>s.end('other app')).listen(3000)"
    http: [3000]
'@
function PutCompose($site, [string]$compose) { return (Upload $site "sitebin-container-compose.yaml" $compose) }

# The rows the site confirmed, in $S.rows (comma separated) for a -From run.
function Confirmed { return @("$($S.rows)".Split(",") | Where-Object { $_ }) }
function Confirm([string[]]$ns) { $S.rows = ((@(Confirmed) + @($ns) | Where-Object { $_ }) -join ",") }
function NextBlock {
    $S.block = [int]$S.block + 1
    return ([int]$S.block * 100000)
}
# AddRows inserts rows through the site and records each one it confirmed; it
# answers how many.
function AddRows($site, [int]$count, [string]$via = "lb") {
    $start = NextBlock
    $got = @()
    foreach ($i in 1..$count) {
        $n = $start + $i
        $r = Req "GET" "$(View $site)/rows/add?n=$n" @() $via 30
        if ($r.code -eq 200 -and $r.body.Trim() -eq "row $n") { $got += "$n" }
    }
    Confirm $got
    return $got.Count
}
# SiteRows: every row the database holds, or $null when the site does not
# answer.
function SiteRows($site, [string]$via = "lb") {
    $r = Req "GET" "$(View $site)/rows" @() $via 30
    if ($r.code -ne 200 -or -not $r.body.StartsWith("rows=")) { return $null }
    return , @($r.body.Trim().Substring(5).Split(",") | Where-Object { $_ })
}
# MissingRows: the rows of $want that the database does not hold, waiting for
# the site to answer; all of $want when it never does.
function MissingRows($site, [string[]]$want, [int]$seconds = 300) {
    $script:have = $null
    WaitUntil $seconds { $script:have = SiteRows $site; $null -ne $script:have } 3000 | Out-Null
    if ($null -eq $script:have) { return , @($want) }
    $set = @{}; foreach ($h in $script:have) { $set[$h] = $true }
    return , @($want | Where-Object { -not $set.ContainsKey($_) })
}
function AssertRows([string]$name, $site, [string[]]$want = @(Confirmed)) {
    $miss = MissingRows $site $want
    Assert $name ($want.Count -gt 0 -and $miss.Count -eq 0) "confirmed $($want.Count), missing $($miss.Count): $(($miss | Select-Object -First 8) -join ',')"
}
# StartRows runs the client in the helper; StopRows ends it, records what the
# site confirmed and answers how many.
function StartRows($site, [string]$name) {
    Remove-Item (Join-Path $work "$name.rows"), (Join-Path $work "$name.stop"), (Join-Path $work "$name.rows.end") -ErrorAction SilentlyContinue
    $start = NextBlock
    Out { docker exec -d sbc-helper sh /work/rowloop.sh "$($site.id).$base" $start 0.2 "/work/$name.rows" "/work/$name.stop" } | Out-Null
}
function StopRows([string]$name) {
    New-Item -ItemType File (Join-Path $work "$name.stop") -Force | Out-Null
    WaitUntil 90 { Test-Path (Join-Path $work "$name.rows.end") } | Out-Null
    $got = @(Get-Content (Join-Path $work "$name.rows") -ErrorAction SilentlyContinue | ForEach-Object { $_.Trim() } | Where-Object { $_ })
    Confirm $got
    return $got.Count
}

# ---- changes of the writer ----
function HaOut([string]$n, [bool]$out) {
    $verb = "enable"; if ($out) { $verb = "disable" }
    HaCmd "$verb server sitebin_https/$n" | Out-Null
    HaCmd "$verb server sitebin_http/$n" | Out-Null
}
# Aside renames the project containers of node $n, which is away. The nodes
# share one engine here, and a container's name is taken once on it: on a
# machine of its own, what runs there is in nobody's way. The node knows its
# containers by their labels, and removes them once it is back (Rejoin asks
# for that). $serves: it still answers whoever reaches it, so it is told where
# the old names are.
function OwnProjects([string]$n) {
    $ids = @((Out { docker ps -aq --filter label=io.sitebin.managed=true --filter "label=io.sitebin.node=$($S.ids[$n])" }) -split "`n" | Where-Object { $_ })
    return @($ids | Where-Object { (Out { docker inspect --format "{{json .Config.Labels}}" $_ }) -notmatch '"io.sitebin.replica":"true"' })
}
function Aside([string]$n, [bool]$serves) {
    foreach ($c in (OwnProjects $n)) {
        $name = "$(Out { docker inspect --format '{{.Name}}' $c })".Trim().TrimStart("/")
        if ($serves) {
            $at = Out { docker inspect --format '{{range $k, $v := .NetworkSettings.Networks}}{{$v.IPAddress}} {{$k}};{{end}}' $c }
            foreach ($a in @("$at".Trim().Split(";") | Where-Object { $_ })) {
                $ip, $net = $a.Split(" ")
                if ($ip) { Out { docker exec --user 0 $Nodes[$n].c sh -c "echo $ip $name.$net >> /etc/hosts" } | Out-Null }
            }
        }
        Out { docker rename $c "away-$name" } | Out-Null
    }
}
# Emergency takes the writer $from away (killed, or cut off from the cluster
# network), waits out the contact and promotes $to. It answers the command's
# output and whether $to writes.
function Emergency([string]$from, [string]$to, [bool]$kill = $false) {
    $e = [int64](Status $from).epoch
    if ($kill) { Out { docker kill -s KILL $Nodes[$from].c } | Out-Null }
    else { Out { docker network disconnect sbc-cluster $Nodes[$from].c } | Out-Null }
    Aside $from (-not $kill)
    HaOut $from $true
    Start-Sleep -Seconds 61
    $r = ClusterCli $to @("promote", "--accept-loss", "--confirm", $from)
    $ok = WaitUntil 180 { (Role $to) -eq "writer" -and [int64](Status $to).epoch -eq ($e + 1) } 2000
    return @{ ok = $ok; out = $r.out }
}
# Rejoin brings an old writer back after Emergency: it follows, and nothing of
# the projects it ran is left.
function Rejoin([string]$n, [bool]$kill = $false) {
    if ($kill) { Out { docker start $Nodes[$n].c } | Out-Null }
    else { Out { docker network connect --ip $Nodes[$n].clu --alias "cluster-$n" sbc-cluster $Nodes[$n].c } | Out-Null }
    HaOut $n $false
    return (WaitUntil 300 { (Role $n) -eq "follower" -and @(OwnProjects $n).Count -eq 0 } 3000)
}
# SwitchHome makes w the writer again when it is not. A switch that w refuses
# because its replica is not up to date after all is asked for again: what the
# status says of w is some seconds old.
function SwitchHome {
    $until = (Get-Date).AddSeconds(1200)
    while ((Get-Date) -lt $until) {
        $cur = WriterNode
        if ($cur -eq "w") { break }
        if ($cur) {
            WaitUntil 900 { (Settled $cur ([int64](Status $cur).epoch)) -and (Promotable $cur "w") } 3000 | Out-Null
            SwitchTo $cur "w" | Out-Null
        }
        if (WaitUntil 45 { (WriterNode) -eq "w" } 3000) { break }
    }
    return (WaitUntil 300 { (Role "w") -eq "writer" -and (Role "f") -eq "follower" -and (Role "t") -eq "follower" } 2000)
}
# Calm is where a step with replicas starts: w writes, the container site
# runs on it, f and t follow and replicate its database.
function Calm([string]$what) {
    $ok = SwitchHome
    $running = WaitUntil 600 { ProjectOn $S.K.id $S.ids.w } 5000
    $repl = WaitReplicating $S.K.id @("f", "t") 900
    Assert "${what}: starts with w the writer, the site running and f and t replicating" ($ok -and $running -and $repl) "writer $(WriterNode), f=$(DbState $S.K.id 'f') t=$(DbState $S.K.id 't')"
    return ($ok -and $running -and $repl)
}
# FreshApp replaces the container site after a step that may have cost its
# database, so that the next steps start from a known state.
function FreshApp {
    if ($S.K) { Api $S.K "DELETE" "" | Out-Null }
    SwitchHome | Out-Null
    $S.rows = ""
    $k = NewContainerSite (FixtureCompose)
    if (-not $k) { Assert "a new container site replaces the last one" $false; return $false }
    $S.K = $k
    $st = WaitStatus $k @("running", "error")
    $answers = WaitUntil 300 { $null -ne (SiteRows $k) } 5000
    Assert "a new container site replaces the last one" ($st.status -eq "running" -and $answers) "$($st.status): $($st.message)"
    AddRows $k 3 | Out-Null
    return $answers
}

# ---- scripts the helper, HAProxy and the agent run (LF line ends) ----
function WriteSh([string]$name, [string]$text) {
    [IO.File]::WriteAllText((Join-Path $work $name), ($text -replace "`r`n", "`n"))
}
function WriteScripts {
    WriteSh "fetchloop.sh" @'
#!/bin/sh
# fetchloop.sh COUNT TARGET URL MARKER OUT: COUNT fetches of URL from TARGET
# (a container on the public network), one line each: the status, and HIT
# when the body holds MARKER.
n=0
: > "$5.part"
while [ "$n" -lt "$1" ]; do
  n=$((n+1))
  code=$(curl -s -o /tmp/fl.body -w '%{http_code}' --max-time 10 --cacert /work/bundle.pem --connect-to "::$2:443" "$3")
  if grep -q "$4" /tmp/fl.body 2>/dev/null; then echo "$code HIT" >> "$5.part"; else echo "$code" >> "$5.part"; fi
  rm -f /tmp/fl.body
  sleep 0.02
done
mv "$5.part" "$5"
'@
    WriteSh "writeloop.sh" @'
#!/bin/sh
# writeloop.sh BASE EDIT PASSWORD PREFIX INTERVAL OUT STOP: uploads
# PREFIX-<n>.txt into the site through HAProxy every INTERVAL seconds until
# STOP exists; one line each: n, the status, the uptime at the answer.
base=$1; edit=$2; pw=$3; prefix=$4; every=$5; out=$6; stop=$7
n=0
: > "$out"
rm -f "$out.end"
while [ ! -f "$stop" ]; do
  n=$((n+1))
  printf '%s' "$prefix-$n" > /tmp/$prefix.txt
  code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 60 --cacert /work/bundle.pem --connect-to ::sbc-haproxy:443 \
    -H "X-Edit-Password: $pw" -F "files=@/tmp/$prefix.txt;filename=$prefix-$n.txt" "https://$base/api/sites/$edit/files")
  echo "$n $code $(cut -d' ' -f1 /proc/uptime)" >> "$out"
  sleep "$every"
done
echo end > "$out.end"
'@
    WriteSh "readloop.sh" @'
#!/bin/sh
# readloop.sh URL INTERVAL OUT STOP: fetches URL through HAProxy every
# INTERVAL seconds until STOP exists; one line each: the status, the uptime.
: > "$3"
rm -f "$3.end"
while [ ! -f "$4" ]; do
  code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 30 --cacert /work/bundle.pem --connect-to ::sbc-haproxy:443 "$1")
  echo "$code $(cut -d' ' -f1 /proc/uptime)" >> "$3"
  sleep "$2"
done
echo end > "$3.end"
'@
    WriteSh "ownloop.sh" @'
#!/bin/sh
# ownloop.sh URL NODE OUT STOP: asks NODE itself, past HAProxy, for its /serve
# and for URL until STOP exists; one line each time: the two statuses.
: > "$3"
rm -f "$3.end"
while [ ! -f "$4" ]; do
  h=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://$2:7444/serve")
  p=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 --cacert /work/bundle.pem --connect-to "::$2:443" "$1")
  echo "$h $p" >> "$3"
  sleep 0.01
done
echo end > "$3.end"
'@
    WriteSh "rowloop.sh" @'
#!/bin/sh
# rowloop.sh HOST START INTERVAL OUT STOP: inserts the rows START+1, START+2,
# ... through the site behind HAProxy until STOP exists; OUT gets the number
# of each row the site confirmed.
n=$2
: > "$4"
rm -f "$4.end"
while [ ! -f "$5" ]; do
  n=$((n+1))
  body=$(curl -s --max-time 30 --cacert /work/bundle.pem --connect-to ::sbc-haproxy:443 "https://$1/rows/add?n=$n")
  [ "$body" = "row $n" ] && echo "$n" >> "$4"
  sleep "$3"
done
echo end > "$4.end"
'@
    WriteSh "dl.sh" @'
#!/bin/sh
# dl.sh URL VIA OUT [OPTION [RATE]]: one slow download of URL (200 KB/s, or
# RATE) through VIA's port 443, with one more option for curl; OUT gets the
# status, the bytes received, curl's exit code, the seconds it took and the
# SHA-256 of what came, once it ended. OUT.log gets curl's own account at
# once: the answer's status line in it says that the download is open.
rm -f "$3.log"
b=/tmp/$(basename "$3")
: > "$b"
r=$(curl -s -v $4 -o "$b" --limit-rate "${5:-200k}" --max-time 150 --cacert /work/bundle.pem --connect-to "::$2:443" \
  -w '%{http_code} %{size_download} %{exitcode} %{time_total}' "$1" 2> "$3.log")
echo "$r $(sha256sum < "$b" | cut -d' ' -f1)" > "$3.part" && mv "$3.part" "$3"
rm -f "$b"
'@
    WriteSh "serial.sh" @'
#!/bin/sh
# serial.sh TARGET HOST: the serial number of the certificate TARGET serves
# for HOST (empty without a handshake), then the HTTP status.
out=$(curl -s -o /dev/null --max-time 20 --cacert /work/bundle.pem --connect-to "::$1:443" -w '%{certs}@@%{http_code}' "https://$2/")
echo "serial=$(echo "$out" | sed -n 's/^Serial Number: *//p' | head -1)"
echo "issuer=$(echo "$out" | sed -n 's/^Issuer: *//p' | head -1)"
echo "code=$(echo "$out" | sed -n 's/.*@@//p' | tail -1)"
'@
    WriteSh "forwards.sh" @'
#!/bin/sh
# forwards.sh BASE COUNT: COUNT requests for the base domain's landing page
# through f; a count per status.
curl -s -o /dev/null -w '%{http_code}\n' --cacert /work/bundle.pem --connect-to ::sbc-f:443 "https://$1/?n=[1-$2]" | sort | uniq -c
'@
    WriteSh "session.sh" @'
#!/bin/sh
# session.sh URL COUNT OUT: up to COUNT requests through HAProxy on one
# kept-alive connection where it can, two a second, until OUT.stop exists;
# one line each: the status and how many new connections the request opened.
# The lines go to stderr, which is not buffered, so a stopped curl loses none.
curl -s --cacert /work/bundle.pem --connect-to ::sbc-haproxy:443 --rate 2/s -o '/tmp/s_#1' \
  -w '%{stderr}%{http_code} %{num_connects}\n' "$1?s=[1-$2]" 2> "$3.part" &
pid=$!
while kill -0 $pid 2>/dev/null; do
  if [ -e "$3.stop" ]; then kill $pid; break; fi
  sleep 0.2
done
wait $pid
mv "$3.part" "$3"
'@
    WriteSh "forged.sh" @'
#!/bin/sh
# forged.sh TARGET PORT URL: a request to TARGET:PORT that starts with a PROXY
# header claiming 198.51.100.9; the status, or 000 when it was refused.
curl -s -o /dev/null -w '%{http_code}' --max-time 20 --cacert /work/bundle.pem --haproxy-protocol \
  --haproxy-clientip 198.51.100.9 --connect-to "::$1:$2" "$3"
'@
    WriteSh "forgedcreate.sh" @'
#!/bin/sh
# forgedcreate.sh BASE TOKEN: creates a site through f's :443 with a PROXY
# header claiming 198.51.100.9; prints the answer's body.
printf 'forged' > /tmp/forged.html
curl -s --max-time 30 --cacert /work/bundle.pem --haproxy-protocol --haproxy-clientip 198.51.100.9 \
  --connect-to ::sbc-f:443 -H "Authorization: Bearer $2" -F "files=@/tmp/forged.html;filename=index.html" "https://$1/api/sites"
'@
    WriteSh "create.sh" @'
#!/bin/sh
# create.sh BASE TOKEN: creates a site through HAProxy; prints the answer's
# body.
printf 'from the helper' > /tmp/helper.html
curl -s --max-time 30 --cacert /work/bundle.pem --connect-to ::sbc-haproxy:443 -H "Authorization: Bearer $2" \
  -F "files=@/tmp/helper.html;filename=index.html" "https://$1/api/sites"
'@
    WriteSh "hastat.sh" @'
#!/bin/sh
# hastat.sh: backend,server,status for every server of HAProxy.
echo 'show stat' | socat stdio /tmp/admin.sock | awk -F, '$1 ~ /^sitebin/ && $2 != "FRONTEND" && $2 != "BACKEND" {print $1","$2","$18}'
'@
    WriteSh "hacmd.sh" @'
#!/bin/sh
# hacmd.sh COMMAND...: one command on HAProxy's admin socket.
echo "$*" | socat stdio /tmp/admin.sock
'@
    WriteSh "rotlog.sh" @'
#!/bin/sh
# rotlog.sh SERVER OUT STOP: HAProxy's status of SERVER once a second until
# STOP exists.
: > "$2"
while [ ! -f "$3" ]; do
  echo 'show stat' | socat stdio /tmp/admin.sock | awk -F, -v s="$1" '$1 == "sitebin_https" && $2 == s {print $18}' >> "$2"
  sleep 1
done
'@
    WriteSh "drainlog.sh" @'
#!/bin/sh
# drainlog.sh SERVER OTHER OUT STOP: once a second until STOP exists,
# HAProxy's status of SERVER and the connections it has given SERVER and
# OTHER so far.
: > "$3"
while [ ! -f "$4" ]; do
  echo 'show stat' | socat stdio /tmp/admin.sock | awk -F, -v s="$1" -v o="$2" \
    '$1 == "sitebin_https" && $2 == s {st=$18; gsub(" ", "", st); a=$8} $1 == "sitebin_https" && $2 == o {b=$8} END {print st, a, b}' >> "$3"
  sleep 1
done
'@
    WriteSh "dlrestart.sh" @'
#!/bin/sh
# dlrestart.sh NODE OTHER URL RATE OUT[=OPTION]... (in sbc-dind): opens a
# download of URL through HAProxy on NODE for each OUT (dl.sh), puts OTHER
# back into the rotation and restarts NODE. Prints the connections HAProxy
# held on NODE and for how many seconds the first download had run. It is one
# script because each docker command from the host may take seconds, and the
# downloads run on.
cd /e2e/work || exit 1
node=$1 other=$2 url=$3 rate=$4
shift 4
ha() { docker exec sbc-haproxy sh /work/hacmd.sh "$*"; }
now() { cut -d' ' -f1 /proc/uptime; }
ha set server "sitebin_https/$other" state drain > /dev/null
t=$(now)
for o in "$@"; do
  opt=; case $o in *=*) opt=${o#*=} ;; esac
  docker exec -d sbc-helper sh /work/dl.sh "$url" sbc-haproxy "/work/${o%%=*}" "$opt" "$rate"
done
n=0
for o in "$@"; do
  until grep -qE '^< HTTP/[^ ]+ 200' "${o%%=*}.log" 2> /dev/null; do
    n=$((n + 1)); if [ $n -gt 100 ]; then echo "${o%%=*} was not answered"; exit 1; fi
    sleep 0.2
  done
done
held=$(ha show stat | awk -F, -v s="$node" '$1 == "sitebin_https" && $2 == s {print $5}')
ha set server "sitebin_https/$other" state ready > /dev/null
echo "$held $(now) $t" | awk '{printf "%d %.1f\n", $1, $2 - $3}'
docker restart "sbc-$node" > /dev/null
'@
    WriteSh "backup-now-t.sh" @'
#!/bin/sh
# backup-now-t.sh: the same for t's data, into its own folder.
set -e
sleep 1
f=/backups/t/hourly-$(date -u +%Y%m%dT%H%M%S).tar.gz
SITEBIN_DATA_DIR=/host/t sitebin backup "$f.part"
mv "$f.part" "$f"
'@
    WriteSh "backup-now.sh" @'
#!/bin/sh
# backup-now.sh: a `sitebin backup` of w's data into the backups folder,
# named like the hourly archives of a real host.
set -e
sleep 1
f=/backups/hourly-$(date -u +%Y%m%dT%H%M%S).tar.gz
SITEBIN_DATA_DIR=/host/w sitebin backup "$f.part"
mv "$f.part" "$f"
'@
}

# ------------------------------------------------------------- the steps ----

function Step1 {
    # W starts as a single instance.
    Assert "w starts as a single instance" (StartNode "w")
    $up = WaitUntil 90 { (& curl.exe -s -o NUL -w "%{http_code}" --max-time 3 "http://127.0.0.1:$($Nodes.w.http)/") -ne "000" }
    Assert "w answers on its published port" $up
    if (-not $up) { Write-Host (Logs "w"); return $false }
    $r = ClusterCli "w" @("init", "--name", "w", "--address", "cluster-w:7443")
    Assert "init makes the instance the cluster's writer, epoch 1" ($r.code -eq 0 -and $r.out -match "this node w \(\S+\) is its writer, epoch 1") $r.out
    Out { docker restart $Nodes.w.c } | Out-Null
    Assert "w serves as the writer after its restart (/serve 200)" (WaitUntil 120 { (Health "w") -eq 200 }) "serve $(Health 'w')"
    Assert "w's /writer answers 200" ((Health "w" "/writer") -eq 200)
    $S.ids = @{ w = (NodeId "w") }

    # The trust bundle: Pebble's issuing root and the cluster's local CA root.
    $pebbleRoot = Helper "curl -sk https://pebble:15000/roots/0"
    $local = ""
    WaitUntil 60 { $script:lr = Dx "sbc-w" "cat /data/caddy/pki/authorities/local/root.crt 2>/dev/null"; $script:lr.Contains("BEGIN CERTIFICATE") } | Out-Null
    $local = $script:lr
    [IO.File]::WriteAllText($bundle, ($pebbleRoot.Trim() + "`n" + $local.Trim() + "`n"))
    Assert "the trust bundle holds Pebble's root and the local CA's root" ($pebbleRoot.Contains("BEGIN CERTIFICATE") -and $local.Contains("BEGIN CERTIFICATE"))

    $ok = WaitUntil 240 { (Req "GET" "https://$base/" @() "lb" 15).code -eq 200 } 3000
    $r = Req "GET" "https://$base/"
    $crt = Serial "haproxy" $base
    # Caddy asks no ACME CA for a name that cannot have a public
    # certificate (localhost and .localhost, .local, .internal, .home.arpa):
    # it issues one from its local authority instead.
    if ($base -match '(^|\.)(localhost|local|internal|home\.arpa)$') {
        Assert "the base domain serves through HAProxy with a certificate from Caddy's local authority" ($ok -and $crt.issuer -match "Caddy Local Authority") "got $(Got $r), issuer '$($crt.issuer)'"
    } else {
        Assert "the base domain serves through HAProxy with a certificate from Pebble" ($ok -and $crt.issuer -match "Pebble") "got $(Got $r), issuer '$($crt.issuer)'"
    }
    if (-not $ok) { return $false }

    # F and T join with a token each.
    $toks = @()
    foreach ($i in 1..2) {
        $t = ClusterCli "w" @("token")
        if ($t.out -match "(sbj_[A-Za-z0-9_\-]+)") { $toks += $Matches[1] }
    }
    Assert "the writer mints two join tokens" ($toks.Count -eq 2 -and $toks[0] -ne $toks[1])
    Assert "f starts with a join token" (StartNode "f" $Image @("SITEBIN_CLUSTER_JOIN=cluster-w:7443", "SITEBIN_CLUSTER_JOIN_TOKEN=$($toks[0])"))
    Assert "t starts with a join token" (StartNode "t" $Image @("SITEBIN_CLUSTER_JOIN=cluster-w:7443", "SITEBIN_CLUSTER_JOIN_TOKEN=$($toks[1])"))
    $joined = WaitUntil 180 { (Role "f") -eq "follower" -and (Role "t") -eq "follower" } 2000
    Assert "f and t join as followers" $joined "f=$(Role 'f') t=$(Role 't')"
    if (-not $joined) { Write-Host (Logs "f"); Write-Host (Logs "t"); return $false }
    $S.ids.f = NodeId "f"; $S.ids.t = NodeId "t"
    $r = ClusterCli "w" @("serve", "on", "f")
    Assert "serve on f is taken" ($r.code -eq 0) $r.out
    Assert "f enters the rotation (/serve 200)" (WaitUntil 120 { (Health "f") -eq 200 }) "serve $(Health 'f')"
    Assert "HAProxy marks f up" (WaitUntil 30 { (HaState "f") -eq "UP" }) (HaState "f")
    Assert "t stays out of the rotation (/serve 503)" ((Health "t") -eq 503)
    Assert "HAProxy keeps t down" ((HaState "t") -like "DOWN*")

    $st = $null
    $ok = WaitUntil 60 {
        $script:st = Status "w"
        if (-not $script:st) { return $false }
        $rows = @($script:st.nodes)
        $f = $rows | Where-Object { $_.name -eq "f" }; $t = $rows | Where-Object { $_.name -eq "t" }
        return ($rows.Count -eq 3 -and $f.contact.currency.in_rotation -eq $true -and $t -and $t.serving -eq $false)
    } 2000
    $st = $script:st
    $raw = (ClusterCli "w" @("status", "--json")).out
    Assert "status lists three nodes at epoch 1, f in rotation, t off" ($ok -and $st.epoch -eq 1) $raw
    $differs = @($st.nodes | Where-Object { @($_.config_differs).Count -gt 0 })
    Assert "no row of status --json names a configuration difference" ($differs.Count -eq 0) $raw
    $peers = Dx "sbc-w" "cat /data/cluster/node/peers.json"
    $fps = @()
    try { $pj = $peers | ConvertFrom-Json; foreach ($p in $pj.fingerprint.PSObject.Properties) { $fps += "$($p.Value)" } } catch {}
    $leaked = @($fps | Where-Object { $_.Length -ge 16 -and $raw.Contains($_) })
    Assert "status --json prints no configuration fingerprint value" ($fps.Count -gt 0 -and $leaked.Count -eq 0) "fingerprints $($fps.Count), printed $($leaked.Count)"

    # A fourth node whose mail password differs is named for it, then removed.
    $t3 = ClusterCli "w" @("token")
    $tok3 = ""; if ($t3.out -match "(sbj_[A-Za-z0-9_\-]+)") { $tok3 = $Matches[1] }
    StartNode "x" $Image @("SITEBIN_CLUSTER_JOIN=cluster-w:7443", "SITEBIN_CLUSTER_JOIN_TOKEN=$tok3", "SITEBIN_SMTP_PASS=another-password") | Out-Null
    $seen = WaitUntil 120 {
        $sx = Status "w"
        if (-not $sx) { return $false }
        $x = @($sx.nodes | Where-Object { $_.name -eq "x" })
        return ($x.Count -eq 1 -and (@($x[0].config_differs) -join ",") -eq "mail")
    } 2000
    $raw = (ClusterCli "w" @("status", "--json")).out
    Assert "a node with another mail password shows config_differs [mail]" $seen $raw
    # It leaves. Step 31 removes nodes: that replaces the CA, and an earlier
    # version, which later steps run on f and t, takes no part any more then.
    $old = SecretSum "w"
    Assert "every node holds the same instance secret" ($old -ne "" -and (SecretSum "f") -eq $old -and (SecretSum "t") -eq $old -and (SecretSum "x") -eq $old)
    $ca = CaSum "w"
    Assert "and the same CA" ($ca -ne "" -and (CaSum "f") -eq $ca -and (CaSum "t") -eq $ca -and (CaSum "x") -eq $ca)
    $r = ClusterCli "x" @("leave")
    Assert "the fourth node leaves" ($r.code -eq 0) $r.out
    Out { docker rm -f $Nodes.x.c } | Out-Null
    $sx = Status "w"
    Assert "status lists three nodes again" ($sx -and @($sx.nodes).Count -eq 3) (ClusterCli "w" @("status")).out
    Assert "the secret and the CA stay" ((SecretSum "w") -eq $old -and (CaSum "w") -eq $ca)
    return $true
}

function Step2 {
    $r = SignUp $Admin "admin"
    Assert "the operator signs up through HAProxy" ($r.code -in 200, 303) "got $(Got $r)"
    SignUp $User "user" | Out-Null
    SignUp $Gone "gone" | Out-Null
    $sync = @("sites", "accounts")

    $A = NewSite "admin" @{ "index.html" = "<h1>v1</h1>"; "about.txt" = "about" }
    Assert "a site is created" $A.ok "got $(Got $A): $($A.body)"
    $S.A = $A
    Assert "the creation reaches every node" (WaitEqual @("sites/$($A.id)") 30) $script:lastDiff
    Assert "the created site has its files on f" ((Tree "f" "sites/$($A.id)").Contains("about.txt"))
    $r = Api $A "POST" "/files?replace=true" "" ((FileArg "index.html" "<h1>v2</h1>") + (FileArg "about.txt" "about"))
    Assert "the site's files are replaced" ($r.code -eq 200) "got $(Got $r): $($r.body)"
    Assert "the replace reaches every node" (WaitEqual @("sites/$($A.id)") 30) $script:lastDiff
    $r1 = Api $A "DELETE" "/files/about.txt"
    $r2 = Upload $A "about-us.txt" "about"
    Assert "a file is renamed (deleted and added)" ($r1.code -in 200, 204 -and $r2.code -eq 200) "got $(Got $r1) $(Got $r2)"
    Assert "the rename reaches every node" (WaitEqual @("sites/$($A.id)") 30) $script:lastDiff
    Assert "the old name is gone on t" (-not (HasFile "t" "sites/$($A.id)/files/about.txt"))

    $B = NewSite "admin" @{ "index.html" = "doomed" }
    WaitEqual @("sites/$($B.id)") 30 | Out-Null
    $r = Api $B "DELETE" ""
    Assert "a site is deleted" ($r.code -in 200, 204) "got $(Got $r): $($r.body)"
    Assert "the deletion of the site's files and settings reaches every node within 30 s" (WaitEqual @("sites/$($B.id)/files", "sites/$($B.id)/meta.json") 30) $script:lastDiff
    # A site's statistics and its log are a unit of their own, whose changes
    # the writer journals at most a minute late (page views change it often).
    Assert "the deleted site's folder, its statistics and log with it, is gone on f and t within 90 s" (WaitEqual @("sites/$($B.id)") 90) $script:lastDiff

    $r = Api $A "POST" "/domains" '{"domain":"docs.customer.test/guide"}'
    Assert "a domain with a path is added" ($r.code -eq 200) "got $(Got $r): $($r.body)"
    $r1 = Api $A "POST" "/domains" '{"domain":"customer.test"}'
    $r2 = Api $A "POST" "/domains" '{"domain":"www.customer.test"}'
    $r3 = Api $A "PUT" "/domains/www.customer.test/redirect" '{"to":"customer.test","code":301}'
    Assert "a domain redirect is set" ($r1.code -eq 200 -and $r2.code -eq 200 -and $r3.code -eq 200) "got $(Got $r1) $(Got $r2) $(Got $r3): $($r3.body)"
    Assert "the domains and the redirect reach every node" (WaitEqual (@("sites/$($A.id)") + $sync) 30) $script:lastDiff

    # A git push (git on the host is required).
    $git = Get-Command git -ErrorAction SilentlyContinue
    Assert "git is on the host" ($null -ne $git)
    if ($git) {
        $C = NewSite "admin" @{ "index.html" = "git v1" }
        $S.C = $C
        $wc = Join-Path $work "git-c"; Remove-Item -Recurse -Force $wc -ErrorAction SilentlyContinue
        New-Item -ItemType Directory -Force $wc | Out-Null
        $askpass = (Join-Path $work "askpass.sh") -replace '\\', '/'
        [IO.File]::WriteAllText($askpass, "#!/bin/sh`ncase `"`$1`" in`n  Username*) echo e2e ;;`n  *) echo `"`$SB_GIT_PASS`" ;;`nesac`n")
        $emptyCfg = Join-Path $work "empty.gitconfig"; [IO.File]::WriteAllText($emptyCfg, "")
        [IO.File]::WriteAllText((Join-Path $wc "index.html"), "git v2")
        $remote = "https://${base}:$HttpsPort/git/$($C.edit).git"
        $g1 = GitRun $wc $C.pw $askpass $emptyCfg @("init", "-q")
        $g2 = GitRun $wc $C.pw $askpass $emptyCfg @("add", "index.html")
        $g3 = GitRun $wc $C.pw $askpass $emptyCfg @("commit", "-q", "-m", "v2")
        $g = GitRun $wc $C.pw $askpass $emptyCfg @("-c", "http.curloptResolve=${base}:${HttpsPort}:127.0.0.1", "-c", "http.sslBackend=schannel",
            "-c", "http.schannelUseSSLCAInfo=true", "-c", "http.schannelCheckRevoke=false", "-c", ("http.sslCAInfo=" + ($bundle -replace '\\', '/')), "push", "-q", $remote, "main")
        Assert "a git push through HAProxy succeeds" ($g.code -eq 0) "code $($g.code) $($g.out) $($g1.out) $($g3.out)"
        Assert "the push reaches every node" (WaitEqual @("sites/$($C.id)") 30) $script:lastDiff
        # A push stores the source; it never deploys, so the site's files stay.
        $head = (GitRun $wc $C.pw $askpass $emptyCfg @("rev-parse", "HEAD")).out.Trim()
        # f's copy is asked through git, never by its files: the writer's sweep,
        # every 10 minutes from its start and so anywhere in this step, collects
        # a repository after a push, which moves its branches from refs/heads/
        # into packed-refs, on f too. ^{commit}: f holds the commit itself, not
        # only its name.
        $script:onF = ""
        $held = WaitUntil 30 {
            $script:onF = Dx "sbc-f" "git --git-dir=/data/sites/$($C.id)/git rev-parse --verify 'refs/heads/main^{commit}' 2>&1"
            return ($script:onF -eq $head)
        }
        Assert "f's copy of the repository holds the pushed commit" ($head -match '^[0-9a-f]{40}$' -and $held) "local $head, f $($script:onF)"
        Assert "the push changed no served file" ((Dx "sbc-f" "cat /data/sites/$($C.id)/files/index.html 2>/dev/null") -eq "git v1")
    }

    # An account deleted through its dashboard form.
    $G = NewSite "gone" @{ "index.html" = "gone soon" }
    $st = Req "GET" "https://$base/account/api/state" @("-b", (Jar "gone"))
    $csrf = ""
    try { $csrf = ($st.body | ConvertFrom-Json).account.csrf } catch {}
    # The account's folder: the one whose account.json holds its address.
    $gid = Dx "sbc-w" "find /data/accounts -name account.json -exec grep -l $Gone {} + 2>/dev/null | head -1"
    $gid = ($gid -replace '^/data/', '') -replace '/account\.json$', ''
    Assert "the account to delete exists on every node" ($gid -and (WaitEqual @($gid, "sites/$($G.id)") 30)) "folder '$gid' $($script:lastDiff)"
    $r1 = Req "POST" "https://$base/account/delete" @("-b", (Jar "gone"), "--data-urlencode", "csrf=$csrf")
    $r2 = Req "POST" "https://$base/account/delete/confirm" @("-b", (Jar "gone"), "--data-urlencode", "csrf=$csrf")
    Assert "the account is deleted through its dashboard form" ($r1.code -eq 200 -and $r2.code -in 200, 303) "got $(Got $r1) $(Got $r2): $($r2.body)"
    Assert "the account's deletion reaches every node within 30 s" (WaitEqual @($gid, "sites/$($G.id)/files", "sites/$($G.id)/meta.json") 30) $script:lastDiff
    Assert "the account's sites and the indexes are the same on every node within 90 s" (WaitEqual (@("sites/$($G.id)") + $sync) 90) $script:lastDiff
    Assert "the deleted account's folder is gone on f and t" ($gid -and -not (HasFile "f" $gid) -and -not (HasFile "t" $gid))
    return $true
}

function GitRun([string]$dir, [string]$pass, [string]$askpass, [string]$emptyCfg, [string[]]$gargs) {
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = "git"; $psi.WorkingDirectory = $dir
    $psi.UseShellExecute = $false; $psi.RedirectStandardOutput = $true; $psi.RedirectStandardError = $true; $psi.CreateNoWindow = $true
    $psi.EnvironmentVariables["GIT_CONFIG_NOSYSTEM"] = "1"
    $psi.EnvironmentVariables["GIT_CONFIG_GLOBAL"] = $emptyCfg
    $psi.EnvironmentVariables["GIT_ASKPASS"] = $askpass
    $psi.EnvironmentVariables["GIT_TERMINAL_PROMPT"] = "0"
    $psi.EnvironmentVariables["SB_GIT_PASS"] = $pass
    $all = @("-c", "credential.helper=", "-c", "user.name=E2E", "-c", "user.email=e2e@example.test", "-c", "init.defaultBranch=main", "-c", "core.autocrlf=false") + $gargs
    $psi.Arguments = (($all | ForEach-Object { '"' + ($_ -replace '"', '\"') + '"' }) -join " ")
    $p = [System.Diagnostics.Process]::Start($psi)
    $so = $p.StandardOutput.ReadToEndAsync(); $se = $p.StandardError.ReadToEndAsync()
    $p.WaitForExit()
    return @{ code = $p.ExitCode; out = ($so.Result + $se.Result) }
}

function Step3 {
    # An untrusted site (an ordinary account's) gets a page that the abuse
    # rules block, while the helper fetches it from f in a loop.
    $U = NewSite "user" @{ "index.html" = "<p>harmless</p>" }
    Assert "an untrusted site is created" $U.ok "got $(Got $U): $($U.body)"
    $S.U = $U
    Assert "f serves the untrusted site" (WaitUntil 30 { (Req "GET" "$(View $U)/" @() "f" 10).code -eq 200 })
    $page = "<!DOCTYPE html><html><head><title>Pay</title></head><body><button data-deeplink=`"tez://upi/pay?pa=payee@example&am=500&cu=INR`">Pay</button></body></html>"
    $part = Join-Path $work "held.log.part"
    Remove-Item (Join-Path $work "held.log"), $part -ErrorAction SilentlyContinue
    Out { docker exec -d sbc-helper sh /work/fetchloop.sh 200 sbc-f "$(View $U)/pay.html" "tez://upi" /work/held.log } | Out-Null
    # The upload races the loop once its first fetch has answered.
    WaitUntil 15 { (Test-Path $part) -and @(Get-Content $part -ErrorAction SilentlyContinue).Count -ge 1 } 100 | Out-Null
    $r = Upload $U "pay.html" $page
    Say "the upload answered $(Got $r)"
    $done = WaitUntil 120 { Test-Path (Join-Path $work "held.log") }
    $lines = @(); if ($done) { $lines = @(Get-Content (Join-Path $work "held.log")) }
    $hits = @($lines | Where-Object { $_ -match "^200 HIT" })
    Assert "a held file is never served by a follower (200 fetches raced against the upload)" ($done -and $lines.Count -eq 200 -and $hits.Count -eq 0) "lines $($lines.Count), hits $($hits.Count)"
    Measure-Note "held file: answers from f during the upload" ((($lines | Group-Object | ForEach-Object { "$($_.Name) x$($_.Count)" }) -join ", "))
    Assert "f ends at 410 for the held page" (WaitUntil 30 { (Req "GET" "$(View $U)/pay.html" @() "f" 10).code -eq 410 }) "got $(Got (Req 'GET' "$(View $U)/pay.html" @() 'f' 10))"

    # A page of an untrusted site that asks for a password: both nodes in the
    # rotation (t stays out of it until the switchover) show a visitor the
    # warning first, and the choice to go on, made on the follower f, holds on
    # the writer w too.
    $InRotation = @("w", "f")
    $P = NewSite "user" @{ "index.html" = "<h1>Members</h1><input type=`"password`">" }
    Assert "an untrusted site with a page that asks for a password is created" $P.ok "got $(Got $P): $($P.body)"
    $script:warned = @()
    WaitUntil 30 { $script:warned = @($InRotation | Where-Object { $r = Req "GET" "$(View $P)/" $Browse $_ 10; $r.code -eq 403 -and $r.body.Contains("asks for a password") }); $script:warned.Count -eq 2 } | Out-Null
    Assert "w and f answer a visitor's navigation with the warning page" ($script:warned.Count -eq 2) "warned on: $($script:warned -join ',')"
    $go = Req "POST" "$(View $P)/_sitebin/continue" @("-H", "Sec-Fetch-Site: same-origin", "--data", "redirect=/") "f" 10
    $cookie = ""
    foreach ($line in ($go.headers -split "\r?\n")) { if ($line -match "^Set-Cookie:\s*([^;]+)") { $cookie = $Matches[1] } }
    Assert "f answers the visitor's choice to go on with a cookie" ($go.code -eq 303 -and $cookie.Contains("sitebin-ok-$($P.id)=")) "got $(Got $go), cookie '$cookie'"
    $through = @($InRotation | Where-Object { $r = Req "GET" "$(View $P)/" ($Browse + @("-H", "Cookie: $cookie")) $_ 10; $r.code -eq 200 -and $r.body.Contains("Members") })
    Assert "the cookie f set lets the visitor through on w and f" ($through.Count -eq 2) "through on: $($through -join ',')"
    return $true
}

function Step4 {
    $V = NewSite "admin" @{ "index.html" = "<!DOCTYPE html><html><head><title>Stats</title></head><body><p>counted</p></body></html>" }
    $S.V = $V
    $r = Api $V "PUT" "/analytics" '{"enabled":true}'
    Assert "analytics are switched on for a site" ($r.code -eq 200) "got $(Got $r): $($r.body)"
    WaitEqual @("sites/$($V.id)") 30 | Out-Null
    $okF = 0; $okW = 0
    foreach ($i in 1..20) { if ((Req "GET" "$(View $V)/" $Browse "f" 15).code -eq 200) { $okF++ } }
    foreach ($i in 1..5) { if ((Req "GET" "$(View $V)/" $Browse "w" 15).code -eq 200) { $okW++ } }
    Assert "20 page views through f and 5 through w are served" ($okF -eq 20 -and $okW -eq 5) "f $okF w $okW"
    $views = -1; $pv = -1
    WaitUntil 60 {
        $a = Api $V "GET" ""
        try { $script:views = [int]($a.body | ConvertFrom-Json).views } catch { $script:views = -1 }
        $o = Api $V "GET" "/analytics/overview?range=last24h"
        try { $script:pv = [int]($o.body | ConvertFrom-Json).totals.views } catch { $script:pv = -1 }
        return ($script:views -eq 25 -and $script:pv -eq 25)
    } 2000 | Out-Null
    Assert "the site's views on the writer are 25, each counted once" ($script:views -eq 25) "views $($script:views)"
    Assert "the analytics day has 25 page views" ($script:pv -eq 25) "page views $($script:pv)"
    return $true
}

function Step5 {
    $D = NewSite "admin" @{ "index.html" = "shop" }
    $S.D = $D
    $r = Api $D "POST" "/domains" '{"domain":"shop.customer.test"}'
    Assert "a custom domain is added to a file site" ($r.code -eq 200) "got $(Got $r): $($r.body)"
    WaitEqual @("sites/$($D.id)", "sites") 30 | Out-Null
    $t0 = Get-Date
    $ok = WaitUntil 180 { $x = Req "GET" "https://shop.customer.test/" @() "f" 30; $x.code -eq 200 -and $x.body -eq "shop" } 3000
    Assert "a handshake at f gets a certificate issued (HTTP-01 through HAProxy)" $ok "got $(Got (Req 'GET' 'https://shop.customer.test/' @() 'f' 30))"
    Measure-Note "first certificate through a follower" ("{0:F0} s" -f ((Get-Date) - $t0).TotalSeconds)
    $sw = Serial "w" "shop.customer.test"
    $sf = Serial "f" "shop.customer.test"
    $stt = Serial "t" "shop.customer.test"
    Assert "w and f serve the same certificate (one serial)" ($sw.serial -and $sw.serial -eq $sf.serial) "w '$($sw.serial)' f '$($sf.serial)'"
    $crt = "caddy/certificates/pebble-14000-dir/shop.customer.test/shop.customer.test.crt"
    $cw = Dx "sbc-w" "sha256sum /data/$crt"; $ct = Dx "sbc-t" "sha256sum /data/$crt"
    Assert "t holds the same certificate in its storage" ($cw -match "^[0-9a-f]{64}" -and $cw -eq $ct) "w '$cw' t '$ct'"
    # Out of rotation a follower's TLS check allows no certificate, so
    # Caddy completes no handshake for an on-demand name there.
    Assert "t, switched off, completes no handshake for the custom domain" (-not $stt.serial -and $stt.code -eq "000") "serial '$($stt.serial)' code $($stt.code)"
    $r = Req "GET" "https://$base/" @() "t" 15
    Assert "t, switched off, answers 503 over TLS for the base domain" ($r.code -eq 503) "got $(Got $r)"
    return $true
}

function Step6 {
    $A = $S.A
    # A follower learns a change of the cluster's state on its next poll
    # round (every 10 s), the writer's running process within one round too.
    $r = ClusterCli "w" @("serve", "off", "f")
    $t0 = Get-Date
    $ok = WaitUntil 12 { (Health "f") -eq 503 } 200
    $took = ((Get-Date) - $t0).TotalSeconds
    Measure-Note "serve off f until f's /serve answers 503" ("{0:F1} s" -f $took)
    Assert "serve off f: f's /serve answers 503 within one poll round (10 s)" $ok (("{0:F1} s" -f $took) + "; $($r.out)")
    Assert "HAProxy takes f out" (WaitUntil 15 { (HaState "f") -like "DOWN*" }) (HaState "f")
    $codes = @(1..10 | ForEach-Object { (Req "GET" "$(View $A)/" @() "lb" 15).code })
    Assert "HAProxy serves through w alone meanwhile" (@($codes | Where-Object { $_ -ne 200 }).Count -eq 0) ($codes -join ",")
    Assert "a request that reaches f's own port anyway is refused with 503" ((Req "GET" "$(View $A)/" @() "f" 15).code -eq 503)

    # A connection opened before a node leaves the rotation: one kept-alive
    # connection through HAProxy while w alone is up, then f in and w out.
    # In TCP mode it stays on w, which then answers 503 to every request on
    # it, unless HAProxy closes it (on-marked-down shutdown-sessions).
    foreach ($f in "session.log", "session.log.stop", "session.log.part") { Remove-Item (Join-Path $work $f) -ErrorAction SilentlyContinue }
    Out { docker exec -d sbc-helper sh /work/session.sh "$(View $A)/" 400 /work/session.log } | Out-Null
    Start-Sleep -Seconds 3
    ClusterCli "w" @("serve", "on", "f") | Out-Null
    $fUp = WaitUntil 30 { (HaState "f") -eq "UP" }
    ClusterCli "w" @("serve", "off", "w") | Out-Null
    $wDown = WaitUntil 30 { (HaState "w") -like "DOWN*" }
    Start-Sleep -Seconds 5
    [IO.File]::WriteAllText((Join-Path $work "session.log.stop"), "")
    $done = WaitUntil 30 { Test-Path (Join-Path $work "session.log") }
    $lines = @(); if ($done) { $lines = @(Get-Content (Join-Path $work "session.log") | Where-Object { $_ -match '^\d{3} \d+$' }) }
    $all503 = @($lines | Where-Object { $_ -match "^503 " }).Count
    $fresh = @($lines | Where-Object { $_ -notmatch " 0$" }).Count
    $codes = @($lines | ForEach-Object { $_.Split(" ")[0] })
    $other = @($codes | Where-Object { $_ -ne "200" -and $_ -ne "503" }).Count
    Measure-Note "kept connection while its node leaves the rotation" ("$($lines.Count) requests, $fresh connections opened, $all503 answered 503, $other failed otherwise; codes: " + ($codes -join ","))
    Assert "HAProxy took f in and w out while the connection was open" ($fUp -and $wDown) "f up $fUp, w down $wDown"
    # A node switched off refuses at once, while HAProxy notices only after
    # two failed checks a second apart: the requests of that moment get 503
    # (and one in flight when HAProxy closes the connection may fail). Then
    # HAProxy closes the connection, and the next request opens one to a
    # node in rotation.
    $first = -1
    for ($i = 0; $i -lt $codes.Count; $i++) { if ($codes[$i] -ne "200") { $first = $i; break } }
    $reopened = -1
    $from = [Math]::Max($first, 1)
    for ($i = $from; $i -lt $lines.Count; $i++) { if ($lines[$i] -notmatch " 0$") { $reopened = $i; break } }
    $after = @(); if ($reopened -ge 0) { $after = @($codes[$reopened..($codes.Count - 1)]) }
    $bad = @($codes | Where-Object { $_ -ne "200" }).Count
    Measure-Note "kept connection: answers that were not 200 before HAProxy closed it" "$bad"
    Assert "a kept connection to a node leaving the rotation gets 503 only until HAProxy marks the node down; then HAProxy closes it and the next request opens one to a node in rotation" ($lines.Count -ge 20 -and $bad -le 6 -and $reopened -ge 0 -and $after.Count -ge 3 -and @($after | Where-Object { $_ -ne "200" }).Count -eq 0) ($codes -join ",")
    ClusterCli "w" @("serve", "on", "w") | Out-Null
    Assert "w is back in the rotation" (WaitUntil 30 { (Health "w") -eq 200 -and (HaState "w") -eq "UP" }) (HaState "w")
    Assert "f is back in the rotation" (WaitUntil 30 { (Health "f") -eq 200 -and (HaState "f") -eq "UP" }) (HaState "f")
    Assert "t's own port refuses content with 503" ((Req "GET" "$(View $A)/" @() "t" 15).code -eq 503)
    Assert "t's own port refuses the base domain with 503" ((Req "GET" "https://$base/" @() "t" 15).code -eq 503)
    return $true
}

function HeaderCounts([string]$hdr) {
    $names = @("Strict-Transport-Security", "X-Content-Type-Options", "Referrer-Policy", "Permissions-Policy", "Content-Security-Policy", "Reporting-Endpoints", "X-Frame-Options", "Alt-Svc", "Content-Encoding")
    $c = @{}
    foreach ($n in $names) { $c[$n] = 0 }
    # the last response's headers only (a 100 Continue comes first)
    $blocks = $hdr -split "\r?\n\r?\n" | Where-Object { $_.Trim() }
    $last = ""; if ($blocks) { $last = @($blocks)[-1] }
    foreach ($line in ($last -split "\r?\n")) {
        $k = $line.Split(":")[0].Trim()
        foreach ($n in $names) { if ($k -ieq $n) { $c[$n]++ } }
    }
    return $c
}
function SameHeaders([string]$what, [string]$url, [string[]]$x = @()) {
    $rw = Req "GET" $url $x "w" 30
    $rf = Req "GET" $url $x "f" 30
    $cw = HeaderCounts $rw.headers; $cf = HeaderCounts $rf.headers
    $more = @()
    foreach ($n in @("Strict-Transport-Security", "X-Content-Type-Options", "Referrer-Policy", "Permissions-Policy", "Content-Security-Policy", "Reporting-Endpoints", "X-Frame-Options")) {
        if ($cf[$n] -gt $cw[$n]) { $more += "$n f=$($cf[$n]) w=$($cw[$n])" }
    }
    Assert "$what through f carries no security header more often than w's own answer" ($rf.code -eq $rw.code -and $more.Count -eq 0) "codes f $(Got $rf) w $(Got $rw); $($more -join '; ')"
    Assert "$what through f carries HSTS and Alt-Svc exactly once" ($cf["Strict-Transport-Security"] -eq 1 -and $cf["Alt-Svc"] -eq 1) "HSTS $($cf['Strict-Transport-Security']) Alt-Svc $($cf['Alt-Svc'])"
}

function Step7 {
    $A = $S.A
    # A token for the helper's requests.
    $csrf = Csrf "admin"
    $r = Req "POST" "https://$base/account/tokens" @("-b", (Jar "admin"), "--data-urlencode", "csrf=$csrf", "--data-urlencode", "name=cluster-e2e")
    $tok = ""; if ($r.body -match '(sbp_[A-Za-z0-9_\-]+)') { $tok = $Matches[1] }
    Assert "the operator mints an API token" ($tok.Length -gt 10) "got $(Got $r)"
    $S.token = $tok

    $o = Helper "sh /work/create.sh $base $tok"
    $hid = ""; try { $hid = ($o | ConvertFrom-Json).id } catch {}
    $prov = Dx "sbc-w" "cat /data/sites/$hid/provenance.jsonl 2>/dev/null"
    Assert "provenance of a site created through HAProxy names the client's address" ($hid -and $prov.Contains("$PublicNet.50")) "site '$hid': $prov"

    $c443 = Helper "sh /work/forged.sh sbc-f 443 https://$base/"
    $c80 = Helper "sh /work/forged.sh sbc-f 80 http://$base/"
    Measure-Note "a forged PROXY header from a client" "f's :443 answered $c443, f's :80 answered $c80"
    $o = Helper "sh /work/forgedcreate.sh $base $tok"
    $fid = ""; try { $fid = ($o | ConvertFrom-Json).id } catch {}
    $prov = ""; if ($fid) { $prov = Dx "sbc-w" "cat /data/sites/$fid/provenance.jsonl 2>/dev/null" }
    Assert "a forged PROXY header never sets the visitor's address (provenance)" (-not $prov.Contains("198.51.100.9") -and ($fid -eq "" -or $prov.Contains("$PublicNet.50"))) "site '$fid': $prov $o"
    $logged = @($Three | Where-Object { (Logs $_).Contains("198.51.100.9") })
    Assert "no node's log names the forged address" ($logged.Count -eq 0) ($logged -join ",")

    # Header counts through f against w's own answers.
    SameHeaders "the landing page" "https://$base/"
    SameHeaders "a site page" "$(View $A)/"
    SameHeaders "a not-found page" "$(View $A)/no-such-page"
    SameHeaders "/_sitebin/embed.js" "https://$base/_sitebin/embed.js"

    # Compression: a 200 KB text page and the dashboard.
    $big = ("cluster mode replicates every file to every node. " * 4100)
    $Z = NewSite "admin" @{ "big.txt" = $big }
    $S.Z = $Z
    WaitEqual @("sites/$($Z.id)") 30 | Out-Null
    $rw = Req "GET" "$(View $Z)/big.txt" @("--compressed") "w" 30
    $rf = Req "GET" "$(View $Z)/big.txt" @("--compressed") "f" 30
    $ce = (HeaderCounts $rf.headers)["Content-Encoding"]
    Assert "a 200 KB text page through f equals w's, with one Content-Encoding" ($rf.code -eq 200 -and $rf.body -eq $rw.body -and $rf.body.Length -gt 200000 -and $ce -eq 1) "f $(Got $rf) len $($rf.body.Length) w len $($rw.body.Length) CE $ce"
    $dw = Req "GET" "https://$base/account" @("--compressed", "-b", (Jar "admin")) "w" 30
    $df = Req "GET" "https://$base/account" @("--compressed", "-b", (Jar "admin")) "f" 30
    $ce = (HeaderCounts $df.headers)["Content-Encoding"]
    $nw = $dw.body -replace 'nonce="[^"]*"', ''; $nf = $df.body -replace 'nonce="[^"]*"', ''
    Assert "the dashboard through f equals w's, with at most one Content-Encoding" ($df.code -eq 200 -and $nf -eq $nw -and $ce -le 1) "f $(Got $df) w $(Got $dw) CE $ce same $($nf -eq $nw)"

    # A 4 MB upload with Expect: 100-continue through f.
    $p = Join-Path $work "four-mb.bin"
    $bytes = New-Object byte[] (4MB); (New-Object Random 7).NextBytes($bytes); [IO.File]::WriteAllBytes($p, $bytes)
    $r = Req "POST" "https://$base/api/sites" @("-b", (Jar "admin"), "-H", "Expect: 100-continue", "-F", "files=@$p;filename=four-mb.bin") "f" 120
    Assert "a 4 MB upload with Expect: 100-continue through f is created" ($r.code -eq 201) "got $(Got $r): $($r.body)"

    Assert "f, without IPv6, is in rotation and forwards the base domain" ((Health "f") -eq 200 -and (Req "GET" "https://$base/" @() "f" 30).code -eq 200)
    $o = Helper "sh /work/forwards.sh $base 2000"
    $tw = Dx "sbc-f" "netstat -tan 2>/dev/null | grep -c TIME_WAIT"
    Assert "2000 forwards through f all answer 200" ($o -match "^\s*2000 200$") $o
    Measure-Note "TIME_WAIT on f after 2000 forwards" $tw

    # The writer vanishes from the cluster network with pooled connections.
    1..3 | ForEach-Object { Req "GET" "https://$base/" @() "f" 30 | Out-Null }
    Out { docker network disconnect sbc-cluster $Nodes.w.c } | Out-Null
    # From the request's sending (curl's pretransfer) to its answer: the
    # connection's user timeout (30 s), which the kernel acts on at its next
    # retransmission timer, then at most a dial (5 s), which a lookup of the
    # vanished node's name can use up; 40 s leaves the kernel's slack.
    $t0 = Get-Date
    $wo = & curl.exe -s -o NUL -w "%{http_code} %{time_pretransfer} %{time_starttransfer}" --max-time 90 --cacert $bundle --ssl-no-revoke --connect-to "::127.0.0.1:$($Nodes.f.https)" "https://$base/"
    $secs = ((Get-Date) - $t0).TotalSeconds
    $wp = "$wo".Split(" ")
    $inv = [Globalization.CultureInfo]::InvariantCulture
    $waited = 999.0
    if ($wp.Count -eq 3) { $waited = [double]::Parse($wp[2], $inv) - [double]::Parse($wp[1], $inv) }
    Assert "with the writer gone, a forwarded request through f answers 503 once the user timeout and one dial ran out (within 40 s of its sending)" ($wp[0] -eq "503" -and $waited -le 40) ("{0} after {1:F1} s (the whole request {2:F1} s)" -f $wp[0], $waited, $secs)
    Measure-Note "writer gone: forwarded request answered" ("{0} after {1:F1} s from its sending (the whole request {2:F1} s)" -f $wp[0], $waited, $secs)
    Out { docker network connect --ip $Nodes.w.clu --alias cluster-w sbc-cluster $Nodes.w.c } | Out-Null
    Assert "forwarding through f works again once the writer is back" (WaitUntil 90 { (Req "GET" "https://$base/" @() "f" 30).code -eq 200 } 3000)
    Assert "f stays in the rotation" (WaitUntil 60 { (Health "f") -eq 200 })
    return $true
}

function Step8 {
    $r = Req "POST" "https://$base/api/sites" @("-b", (Jar "admin"), "-F", "mode=container",
        "-F", "files=@$fx\sitebin-container-compose.yaml;filename=sitebin-container-compose.yaml",
        "-F", "files=@$fx\app\package.json;filename=app/package.json",
        "-F", "files=@$fx\app\server.js;filename=app/server.js") "lb" 120
    Assert "a container site is created through HAProxy" ($r.code -eq 201) "got $(Got $r): $($r.body)"
    if ($r.code -ne 201) { return $false }
    $sx = $r.body | ConvertFrom-Json
    $K = @{ ok = $true; id = $sx.id; edit = ($sx.edit_url -split "/e/")[1]; pw = $sx.edit_password }
    $S.K = $K
    Say "pulling images, installing the app and initialising MySQL takes a while"
    $ok = WaitUntil 900 { $x = Api $K "GET" ""; try { $c = ($x.body | ConvertFrom-Json).container.status; $c -eq "running" -or $c -eq "error" } catch { $false } } 5000
    $x = Api $K "GET" ""; $cs = ""; try { $cs = ($x.body | ConvertFrom-Json).container.status } catch {}
    Assert "the project runs" ($cs -eq "running") "status $cs"
    $ok = WaitUntil 300 { $y = Req "GET" "$(View $K)/" @() "lb" 30; $y.body.Contains("mysql=8.4") } 5000
    Assert "the app answers through HAProxy" $ok
    $p = Projects $K.id
    Assert "the project runs on w only, labelled with w's node id" (ProjectOn $K.id $S.ids.w) (($p.GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ", ")
    $warn = @()
    foreach ($n in $Three) {
        $raw = (ClusterCli $n @("status", "--json")).out
        if ($raw -match '(?i)"warnings":\s*\[[^\]]*image') { $warn += $n }
    }
    Assert "no node's status carries an image warning" ($warn.Count -eq 0) ($warn -join ",")
    SameHeaders "a container page" "$(View $K)/"

    # Every follower gets a replica of the database, and drops its copy of
    # the files.
    Assert "f and t report the database replicating" (WaitReplicating $K.id @("f", "t") 900) "f=$(DbState $K.id 'f') t=$(DbState $K.id 't')"
    foreach ($n in "f", "t") {
        Assert "files/db is gone from ${n}'s copy" (WaitUntil 120 { -not (HasFile $n "sites/$($K.id)/files/db") } 3000)
        Assert "$n has a replica container and network of its own, and no project" (@(ReplicaContainers $K.id $S.ids[$n]).Count -eq 1 -and @(ReplicaNetworks $K.id).Count -ge 1) ((ReplicaContainers $K.id) -join ",")
    }
    $S.rows = ""; $S.block = 0
    Assert "the site confirms rows in its database" ((AddRows $K 5) -eq 5)

    $r = Api $K "POST" "/domains" '{"domain":"app.customer.test"}'
    Assert "a custom domain is added to the container site" ($r.code -eq 200) "got $(Got $r): $($r.body)"
    WaitUntil 30 { (Dx "sbc-f" "cat /data/sites/$($K.id)/meta.json 2>/dev/null").Contains("app.customer.test") } | Out-Null
    ClusterCli "w" @("serve", "off", "w") | Out-Null
    WaitUntil 30 { (HaState "w") -like "DOWN*" } | Out-Null
    $ok = WaitUntil 180 { $y = Req "GET" "https://app.customer.test/" @() "lb" 30; $y.code -eq 200 -and $y.body.Contains("mysql=8.4") } 3000
    Assert "with w switched off, the container's domain answers through f" $ok "got $(Got (Req 'GET' 'https://app.customer.test/' @() 'lb' 30))"
    ClusterCli "w" @("serve", "on", "w") | Out-Null
    Assert "w is back in the rotation" (WaitUntil 30 { (HaState "w") -eq "UP" })
    return $true
}

# LogTime: the time of the first log line of $n since $since that holds $text.
function LogTime([string]$n, [string]$text, [string]$since) {
    foreach ($line in ((Logs $n $since) -split "`n")) {
        if ($line.Contains($text) -and $line -match "time=(\S+)") { return [DateTime]::Parse($Matches[1]).ToUniversalTime() }
    }
    return $null
}
# Gaps reads a write loop's log: the writes acknowledged (2xx), the longest
# gap between two of them, the writes a node refused (any other status) and
# those cut without an answer (000: the connection closed, as HAProxy closes
# every one to a node it marks down).
function Gaps([string]$file) {
    $ok = @(); $refused = @(); $cut = 0
    foreach ($l in (Get-Content $file)) {
        $p = $l.Split(" ")
        if ($p.Count -lt 3) { continue }
        if ($p[1] -match "^2\d\d$") { $ok += , @([int]$p[0], [double]$p[2]) }
        elseif ($p[1] -eq "000") { $cut++ }
        else { $refused += $p[1] }
    }
    $longest = 0.0
    for ($i = 1; $i -lt $ok.Count; $i++) { $g = $ok[$i][1] - $ok[$i - 1][1]; if ($g -gt $longest) { $longest = $g } }
    return @{ acked = @($ok | ForEach-Object { $_[0] }); longest = $longest; refused = $refused; cut = $cut }
}
# Rotation reads a rotlog.sh log: HAProxy's states of one node, sampled every
# second, as runs ("UP x12 > NOLB x7 > DOWN x3 > UP x4"), and the first
# state that was not UP.
function Rotation([string]$file) {
    $samples = @(Get-Content (Join-Path $work $file) -ErrorAction SilentlyContinue | ForEach-Object { $_.Trim() } | Where-Object { $_ })
    $runs = @(); $last = $null; $n = 0; $firstOut = ""
    foreach ($s in $samples) {
        if (-not $firstOut -and $s -ne "UP") { $firstOut = $s }
        if ($s -eq $last) { $n++; continue }
        if ($null -ne $last) { $runs += "$last x$n" }
        $last = $s; $n = 1
    }
    if ($null -ne $last) { $runs += "$last x$n" }
    $text = "no samples"; if ($runs.Count -gt 0) { $text = $runs -join " > " }
    return @{ runs = $text; firstOut = $firstOut }
}
# Refused503: how long node n took for each 503 it answered since $since to
# an upload into the site whose edit id is $edit (its request log), in ms:
# before, by the process that ran at $since; after, by any process that
# started since (from its "sitebin backend up" line on).
function Refused503([string]$n, [string]$since, [string]$edit) {
    $r = @{ before = @(); after = @() }
    $key = "before"
    foreach ($line in ((Logs $n $since) -split "`n")) {
        if ($line.Contains('msg="sitebin backend up"')) { $key = "after"; continue }
        if ($line.Contains("method=POST") -and $line.Contains("path=/api/sites/$edit/files status=503 ") -and $line -match " ms=(\d+) ") { $r[$key] += [int]$Matches[1] }
    }
    return $r
}
# Refusals: a write loop's refused writes as status x count, for a detail.
function Refusals($g) {
    if ($g.refused.Count -eq 0) { return "none" }
    return (($g.refused | Group-Object | ForEach-Object { "$($_.Name) x$($_.Count)" }) -join ", ")
}
function Acked([string]$file, [string]$prefix) {
    $g = Gaps $file
    return @($g.acked | ForEach-Object { "$prefix-$_.txt" })
}
function MissingOn([string]$n, $site, [string[]]$names) {
    $have = Dx $Nodes[$n].c "ls /data/sites/$($site.id)/files 2>/dev/null"
    $set = @{}; foreach ($h in ($have -split "`n")) { $set[$h.Trim()] = $true }
    return @($names | Where-Object { -not $set.ContainsKey($_) })
}
function NoHalfCerts {
    $bad = @()
    foreach ($n in $Three) {
        $o = Dx $Nodes[$n].c 'cd /data/caddy/certificates 2>/dev/null && for k in */*/*.key; do [ -e $k ] || continue; c=${k%.key}.crt; [ -f $c ] || echo $k; done'
        if ($o) { $bad += "${n}: $o" }
    }
    return $bad
}

function Step9 {
    $J = NewSite "admin" @{ "index.html" = "journal" }
    $R = NewSite "admin" @{ "index.html" = "read me" }
    $S.J = $J; $S.R = $R
    WaitEqual @("sites/$($J.id)", "sites/$($R.id)") 30 | Out-Null
    $L = NewSite "admin" @{ "index.html" = "late" }
    Api $L "POST" "/domains" '{"domain":"late.customer.test"}' | Out-Null
    WaitEqual @("sites/$($L.id)") 30 | Out-Null
    # What w's end does to a connection still open on it, measured, not
    # asserted: slow downloads of a 16 MiB file, one to w's own port and two
    # through HAProxy, opened while f is drained there so that both land on
    # w (t is switched off), all still running when w ends.
    $bigBytes = 16MB
    $B = NewSite "admin" @{ "big.txt" = ("x" * $bigBytes) }
    if (-not $B.ok) { Say "the 16 MiB site for the download measurement could not be made: $($B.code) $($B.body)" }
    WaitEqual @("sites/$($B.id)") 60 | Out-Null
    $dls = @(@{ out = "dl-own.out"; via = "sbc-w"; what = "to w's own port" },
        @{ out = "dl-lb1.out"; via = "sbc-haproxy"; what = "through HAProxy to w, first" },
        @{ out = "dl-lb2.out"; via = "sbc-haproxy"; what = "through HAProxy to w, second" })
    foreach ($d in $dls) { Remove-Item (Join-Path $work $d.out) -ErrorAction SilentlyContinue }
    HaCmd "set server sitebin_https/f state drain" | Out-Null
    $dlAt = (Get-Date).ToUniversalTime()
    foreach ($d in $dls) { Out { docker exec -d sbc-helper sh /work/dl.sh "$(View $B)/big.txt" $d.via "/work/$($d.out)" } | Out-Null }
    Start-Sleep -Seconds 2
    HaCmd "set server sitebin_https/f state ready" | Out-Null
    WaitUntil 15 { (HaState "f") -eq "UP" } | Out-Null

    foreach ($f in "w9.log", "w9.stop", "r9.log", "r9.stop", "rot-f.log", "rot-f.stop", "rot-w.log", "rot-t.log") { Remove-Item (Join-Path $work $f) -ErrorAction SilentlyContinue }
    Out { docker exec -d sbc-haproxy sh /work/rotlog.sh f /work/rot-f.log /work/rot-f.stop } | Out-Null
    Out { docker exec -d sbc-haproxy sh /work/rotlog.sh w /work/rot-w.log /work/rot-f.stop } | Out-Null
    Out { docker exec -d sbc-haproxy sh /work/rotlog.sh t /work/rot-t.log /work/rot-f.stop } | Out-Null
    Out { docker exec -d sbc-helper sh /work/writeloop.sh $base $J.edit $J.pw w 0.2 /work/w9.log /work/w9.stop } | Out-Null
    Out { docker exec -d sbc-helper sh /work/readloop.sh "$(View $R)/" 0.1 /work/r9.log /work/r9.stop } | Out-Null
    WaitUntil 30 { (Gaps (Join-Path $work "w9.log")).acked.Count -ge 5 } 500 | Out-Null
    # An issuance in flight: a handshake for a new domain at f, just before.
    Out { docker exec -d sbc-helper curl -s -o /dev/null --max-time 120 --cacert /work/bundle.pem --connect-to ::sbc-f:443 https://late.customer.test/ } | Out-Null
    Start-Sleep -Milliseconds 300
    Assert "both followers replicate before the switchover" (WaitReplicating $S.K.id @("f", "t") 600)
    StartRows $S.K "n9"
    $since = Stamp
    $out = SwitchTo "w" "t"
    Say "switch: $($out -replace "`n", ' / ')"
    $settled = WaitUntil 180 { Settled "t" 2 } 2000
    Assert "the planned switchover makes t the writer of epoch 2" $settled "w=$(Role 'w') f=$(Role 'f') t=$(Role 't') epochs $((Epochs).Values -join ',')"
    Start-Sleep -Seconds 3
    New-Item -ItemType File (Join-Path $work "w9.stop"), (Join-Path $work "r9.stop"), (Join-Path $work "rot-f.stop") -Force | Out-Null
    WaitUntil 90 { (Test-Path (Join-Path $work "w9.log.end")) -and (Test-Path (Join-Path $work "r9.log.end")) } | Out-Null

    $g = Gaps (Join-Path $work "w9.log")
    $acked = @($g.acked | ForEach-Object { "w-$_.txt" })
    $miss = MissingOn "t" $J $acked
    Assert "a planned switchover loses no acknowledged write (every one is on t)" ($acked.Count -gt 5 -and $miss.Count -eq 0) "acked $($acked.Count), missing $($miss -join ',')"
    $pauseLine = ""
    foreach ($line in ((Logs "w" $since) -split "`n")) { if ($line -match "switchover to t: done; t is the writer of epoch 2; writes paused for ([0-9][0-9a-z.]*)") { $pauseLine = $Matches[1] } }
    $holding = LogTime "w" "switchover to t: holding" $since
    $stopped = LogTime "w" "containers: projects stopped for the change of the cluster's writer" $since
    $tWriter = LogTime "t" "cluster: this node starts as the writer" $since
    $tStarted = LogTime "t" "containers: started" $since
    $projStop = 0.0; if ($holding -and $stopped) { $projStop = ($stopped - $holding).TotalSeconds }
    $projStart = 0.0; if ($tWriter -and $tStarted) { $projStart = ($tStarted - $tWriter).TotalSeconds }
    $bound = 30 + 5 + $projStop + $projStart
    Measure-Note "switchover pause (w's log)" ("$pauseLine; writes refused: $($g.refused.Count), cut: $($g.cut)")
    Assert "no held write is refused during a planned switchover" ($g.refused.Count -eq 0) "refused $(Refusals $g), cut $($g.cut)"
    Assert "no held write is cut during a planned switchover" ($g.cut -eq 0) "cut $($g.cut), refused $(Refusals $g); HAProxy: $(HaAbnormal $since)"
    # The writer drains with /serve 404, HAProxy's soft stop: no new
    # connections, the open ones kept. t, switched off, answers 503 and stays
    # down until it serves as the writer.
    $rotW = Rotation "rot-w.log"; $rotT = Rotation "rot-t.log"
    Measure-Note "HAProxy's states during the switchover" "w: $($rotW.runs); t: $($rotT.runs)"
    Assert "HAProxy soft-stops w (NOLB) as its switchover begins, before it marks it down" ($rotW.firstOut -like "NOLB*") "w: $($rotW.runs)"
    # The downloads that were open on w as it ended.
    $wEnds = LogTime "w" "this node is no longer the writer" $since
    WaitUntil 150 { @($dls | Where-Object { -not (Test-Path (Join-Path $work $_.out)) }).Count -eq 0 } 2000 | Out-Null
    foreach ($d in $dls) {
        $o = ""; try { $o = ([IO.File]::ReadAllText((Join-Path $work $d.out))).Trim() } catch { }
        $p = @($o -split " ")
        if ($p.Count -lt 4) { Measure-Note "a download open on w as it ends, $($d.what)" "no result: $o"; continue }
        $rel = "an unknown time"
        if ($wEnds) { $rel = "{0:F1} s" -f ($dlAt.AddSeconds([double]$p[3]) - $wEnds).TotalSeconds }
        Measure-Note "a download open on w as it ends, $($d.what)" ("status {0}, {1:F1} of {2:F1} MiB, curl exit {3} after {4} s: it ended {5} after w logged that it is no longer the writer" -f $p[0], ([double]$p[1] / 1MB), ($bigBytes / 1MB), $p[2], $p[3], $rel)
    }
    Measure-Note "HAProxy's abnormal connections since the switchover began" (HaAbnormal $since)
    Api $B "DELETE" "" | Out-Null
    Measure-Note "longest gap between acknowledged writes" ("{0:F1} s (bound {1:F1} s = 30 + 5 + project stop {2:F1} s + project start {3:F1} s)" -f $g.longest, $bound, $projStop, $projStart)
    Assert "the longest gap between acknowledged writes is within 30 s plus the drain lead and the project's stop and start" ($g.longest -le $bound) ("{0:F1} s > {1:F1} s" -f $g.longest, $bound)
    $reads = @(Get-Content (Join-Path $work "r9.log") | Where-Object { $_ })
    $failed = @($reads | Where-Object { -not $_.StartsWith("200 ") })
    Assert "no read through HAProxy fails during the switchover" ($reads.Count -gt 20 -and $failed.Count -eq 0) "reads $($reads.Count), failed $($failed.Count): $($failed[0..4] -join '; '); HAProxy: $(HaAbnormal $since)"
    Measure-Note "reads during the switchover" "$($reads.Count), failed $($failed.Count)"
    # Every node holds the certificate; the nodes in rotation serve it (a
    # node out of rotation completes no handshake for a custom domain).
    $lateCrt = "caddy/certificates/pebble-14000-dir/late.customer.test/late.customer.test.crt"
    $late = WaitUntil 60 {
        foreach ($n in $Three) {
            if (-not (HasFile $n $lateCrt)) { return $false }
            if ((Health $n) -eq 200 -and -not (Serial $n "late.customer.test").serial) { return $false }
        }
        return $true
    } 3000
    Assert "the domain whose issuance was in flight is held by every node and served by those in rotation within 60 s" $late
    $half = NoHalfCerts
    Assert "no node holds a certificate key without its certificate" ($half.Count -eq 0) ($half -join "; ")
    Assert "role on t answers writer" ((Role "t") -eq "writer")
    $cok = WaitUntil 300 { ProjectOn $S.K.id $S.ids.t } 5000
    Assert "the container runs on t with t's label, and none on w" $cok ((Projects $S.K.id).GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ", "
    $went = StopRows "n9"
    Measure-Note "rows confirmed around the switchover" "$went"
    AssertRows "after the switchover to t every confirmed row is there" $S.K
    Assert "the old writer goes on as a replica" (WaitReplicating $S.K.id @("w") 600) (DbState $S.K.id "w")
    Assert "the old writer needs no new copy of the database" ((Clones "w" $S.K.id $since) -eq 0)
    $rot = @(Get-Content (Join-Path $work "rot-f.log") | Where-Object { $_ })
    $notUp = @($rot | Where-Object { $_ -ne "UP" })
    Assert "f stays in HAProxy's rotation throughout (sampled every second)" ($rot.Count -gt 5 -and $notUp.Count -eq 0) "samples $($rot.Count), not up $($notUp.Count): $($notUp -join ',')"
    Measure-Note "f's rotation samples during the switchover" "$($rot.Count), all UP: $($notUp.Count -eq 0)"

    # And back to w, the same checks without the measurement, once w follows
    # again and t reports it promotable.
    WaitUntil 180 { (Settled "t" 2) -and (Health "w") -eq 200 -and (Promotable "t" "w") -and (HaState "w") -eq "UP" -and (HaState "t") -eq "UP" } 2000 | Out-Null
    foreach ($f in "w9b.log", "w9b.stop", "r9b.log", "r9b.stop", "rot-wb.log", "rot-tb.log", "rot-b.stop") { Remove-Item (Join-Path $work $f) -ErrorAction SilentlyContinue }
    Out { docker exec -d sbc-haproxy sh /work/rotlog.sh w /work/rot-wb.log /work/rot-b.stop } | Out-Null
    Out { docker exec -d sbc-haproxy sh /work/rotlog.sh t /work/rot-tb.log /work/rot-b.stop } | Out-Null
    Out { docker exec -d sbc-helper sh /work/writeloop.sh $base $J.edit $J.pw b 0.2 /work/w9b.log /work/w9b.stop } | Out-Null
    Out { docker exec -d sbc-helper sh /work/readloop.sh "$(View $R)/" 0.1 /work/r9b.log /work/r9b.stop } | Out-Null
    WaitUntil 30 { (Gaps (Join-Path $work "w9b.log")).acked.Count -ge 5 } 500 | Out-Null
    StartRows $S.K "n9b"
    $sinceBack = Stamp
    $out = SwitchTo "t" "w"
    Say "switch back: $($out -replace "`n", ' / ')"
    $settled = WaitUntil 180 { Settled "w" 3 } 2000
    Assert "the switch back makes w the writer of epoch 3" $settled "w=$(Role 'w') f=$(Role 'f') t=$(Role 't')"
    Start-Sleep -Seconds 3
    New-Item -ItemType File (Join-Path $work "w9b.stop"), (Join-Path $work "r9b.stop"), (Join-Path $work "rot-b.stop") -Force | Out-Null
    WaitUntil 90 { (Test-Path (Join-Path $work "w9b.log.end")) -and (Test-Path (Join-Path $work "r9b.log.end")) } | Out-Null
    $gb = Gaps (Join-Path $work "w9b.log")
    $acked = @($gb.acked | ForEach-Object { "b-$_.txt" })
    $miss = MissingOn "w" $J $acked
    Assert "the switch back loses no acknowledged write" ($acked.Count -gt 5 -and $miss.Count -eq 0) "acked $($acked.Count), missing $($miss -join ',')"
    $pauseBack = ""
    foreach ($line in ((Logs "t" $sinceBack) -split "`n")) { if ($line -match "switchover to w: done; w is the writer of epoch 3; writes paused for ([0-9][0-9a-z.]*)") { $pauseBack = $Matches[1] } }
    Measure-Note "switch back pause (t's log)" ("$pauseBack; writes refused: $($gb.refused.Count), cut: $($gb.cut)")
    # w is in rotation as the switch back begins, so a write can reach it
    # on a connection HAProxy opened before its check saw w's 404. A
    # draining node refuses such a write at once, with 503, rather than
    # forward it to t, which would hold it until w's own restart cut it.
    # Any other refusal, one by w's new process, and any on t or f, is a
    # write the hold failed.
    $rw = Refused503 "w" $sinceBack $J.edit; $rt = Refused503 "t" $sinceBack $J.edit; $rf = Refused503 "f" $sinceBack $J.edit
    $byW = @($rw.before); $byWNew = @($rw.after); $byT = @($rt.before) + @($rt.after); $byF = @($rf.before) + @($rf.after)
    $slow = @($byW | Where-Object { $_ -ge 1000 })
    $other = @($gb.refused | Where-Object { $_ -ne "503" })
    Assert "a write refused during the switch back is only the target's own 503, answered at once before its restart" ($other.Count -eq 0 -and $gb.refused.Count -eq $byW.Count -and $byWNew.Count -eq 0 -and $byT.Count -eq 0 -and $byF.Count -eq 0 -and $slow.Count -eq 0) "refused $(Refusals $gb); 503 logged by w before its restart: $($byW.Count) ($(($byW | ForEach-Object { "$_ ms" }) -join ', ')), by w after it: $($byWNew.Count), by t: $($byT.Count), by f: $($byF.Count)"
    Measure-Note "switch back: writes the target refused while it drained" "$($byW.Count)"
    Assert "no held write is cut during the switch back" ($gb.cut -eq 0) "cut $($gb.cut), refused $(Refusals $gb); HAProxy: $(HaAbnormal $sinceBack)"
    # Both in rotation as it begins: the writer t from its holding and the
    # target w from t's notice answer /serve 404, HAProxy's soft stop.
    $rotW = Rotation "rot-wb.log"; $rotT = Rotation "rot-tb.log"
    Measure-Note "HAProxy's states during the switch back" "t: $($rotT.runs); w: $($rotW.runs)"
    Assert "HAProxy soft-stops t (NOLB) as its switch back begins, before it marks it down" ($rotT.firstOut -like "NOLB*") "t: $($rotT.runs)"
    Assert "HAProxy soft-stops w (NOLB) as the switch back to it begins, before it marks it down" ($rotW.firstOut -like "NOLB*") "w: $($rotW.runs)"
    $reads = @(Get-Content (Join-Path $work "r9b.log") | Where-Object { $_ })
    $failed = @($reads | Where-Object { -not $_.StartsWith("200 ") })
    Assert "no read fails during the switch back" ($reads.Count -gt 20 -and $failed.Count -eq 0) "reads $($reads.Count), failed $($failed.Count); HAProxy: $(HaAbnormal $sinceBack)"
    Assert "the container runs on w again, and none on t" (WaitUntil 300 { ProjectOn $S.K.id $S.ids.w } 5000)
    StopRows "n9b" | Out-Null
    AssertRows "after the switch back every confirmed row is there" $S.K
    Assert "t goes on as a replica without a new copy" ((WaitReplicating $S.K.id @("t") 600) -and (Clones "t" $S.K.id $sinceBack) -eq 0) "$(DbState $S.K.id 't'), copies $(Clones 't' $S.K.id $sinceBack)"
    $half = NoHalfCerts
    Assert "still no certificate key without its certificate" ($half.Count -eq 0) ($half -join "; ")
    return $true
}

function Step10 {
    $J = $S.J
    $rows = @(
        @{ name = "w killed while it holds at paused"; crash = "w"; holds = "w"; step = "paused"; commits = $false },
        @{ name = "w killed while it holds at frozen"; crash = "w"; holds = "w"; step = "frozen"; commits = $false },
        @{ name = "w killed while it holds at prepared"; crash = "w"; holds = "w"; step = "prepared"; commits = $false },
        @{ name = "w killed while it holds at confirmed"; crash = "w"; holds = "w"; step = "confirmed"; commits = $true },
        @{ name = "t killed while it holds at catching-up"; crash = "t"; holds = "t"; step = "catching-up"; commits = $false },
        @{ name = "t killed while it holds at committed"; crash = "t"; holds = "t"; step = "committed"; commits = $true },
        @{ name = "w killed while t holds at committed"; crash = "w"; holds = "t"; step = "committed"; commits = $true }
    )
    $i = 0
    foreach ($row in $rows) {
        $i++
        Write-Host "   -- $($row.name)" -ForegroundColor DarkCyan
        # Every row starts with w the writer, switched back once the
        # previous row's restart has settled and w is promotable again.
        if ((WriterNode) -ne "w") {
            $cur = WriterNode
            WaitUntil 900 { (Settled $cur ([int64](Status $cur).epoch)) -and (Promotable $cur "w") } 3000 | Out-Null
            SwitchTo $cur "w" | Out-Null
            WaitUntil 180 { (Role "w") -eq "writer" -and (Role "t") -eq "follower" -and (Role "f") -eq "follower" } 2000 | Out-Null
        }
        $e = [int64](Status "w").epoch
        # A row starts from a calm cluster: every node at w's epoch, f in the
        # rotation and t promotable again after the previous row's restart,
        # so that the switch is not refused for want of them.
        WaitUntil 900 { (Settled "w" $e) -and (Health "f") -eq 200 -and (Promotable "w" "t") } 3000 | Out-Null
        WaitUntil 600 { ProjectOn $S.K.id $S.ids.w } 5000 | Out-Null
        $log = "k$i.log"; $stop = "k$i.stop"
        Remove-Item (Join-Path $work $log), (Join-Path $work $stop), (Join-Path $work "$log.end") -ErrorAction SilentlyContinue
        Out { docker exec -d sbc-helper sh /work/writeloop.sh $base $J.edit $J.pw "k$i" 0.2 "/work/$log" "/work/$stop" } | Out-Null
        WaitUntil 60 { (Gaps (Join-Path $work $log)).acked.Count -ge 2 } 500 | Out-Null
        StartRows $S.K "n10-$i"
        Start-Sleep -Seconds 3
        $since = Stamp
        Hold $row.holds $row.step
        # The switch runs in the background, because the kill ends it; one
        # refused for a passing reason is asked again, the old answer removed
        # first so that it is never read twice.
        Dx $Nodes.w.c "rm -f /tmp/switch.out" | Out-Null
        Out { docker exec -d $Nodes.w.c sh -c "sitebin cluster switch t --serve > /tmp/switch.out 2>&1" } | Out-Null
        $held = WaitUntil 120 {
            if (LogHas $row.holds "cluster: test hold at $($row.step)" $since) { return $true }
            $o = Dx $Nodes.w.c "cat /tmp/switch.out 2>/dev/null"
            if (SwitchAgain $o) {
                Dx $Nodes.w.c "rm -f /tmp/switch.out" | Out-Null
                Start-Sleep -Seconds 2
                Out { docker exec -d $Nodes.w.c sh -c "sitebin cluster switch t --serve > /tmp/switch.out 2>&1" } | Out-Null
            }
            return $false
        } 500
        Assert "$($row.name): the switchover reaches the held step" $held (Dx $Nodes.w.c "cat /tmp/switch.out 2>/dev/null")
        Out { docker kill -s KILL $Nodes[$row.crash].c } | Out-Null
        New-Item -ItemType File (Join-Path $work $stop) -Force | Out-Null
        WaitUntil 90 { Test-Path (Join-Path $work "$log.end") } | Out-Null
        $acked = Acked (Join-Path $work $log) "k$i"
        if ($row.holds -ne $row.crash) { Release $row.holds }
        # docker kill counts as a stop the operator made, so the restart
        # policy leaves the node down: start it as a host's supervisor would.
        Out { docker start $Nodes[$row.crash].c } | Out-Null
        if ($row.holds -eq $row.crash) { WaitUntil 30 { Running $Nodes[$row.crash].c } | Out-Null; Release $row.crash }
        $writer = "w"; $epoch = $e
        if ($row.commits) { $writer = "t"; $epoch = $e + 1 }
        $ok = WaitUntil 90 {
            $roles = @($Three | ForEach-Object { Role $_ })
            if (@($roles | Where-Object { $_ -eq "writer" }).Count -ne 1) { return $false }
            $ep = @((Epochs).Values | Select-Object -Unique)
            return ($ep.Count -eq 1)
        } 2000
        $rolesNow = ($Three | ForEach-Object { "$_=$(Role $_)" }) -join " "
        Assert "$($row.name): within 90 s exactly one node reports writer and the members agree on the epoch" $ok "$rolesNow epochs $(((Epochs).GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ',')"
        # The wait above can end while the old writer still restarts: it
        # ends up to 5 s after it learns of the new writer (its listener
        # drains), so its role is not readable until it is back.
        $settled = WaitUntil 30 { ((WriterNode) -eq $writer) -and (Settled $writer $epoch) } 1000
        $wn = WriterNode
        Assert "$($row.name): the writer is the expected one" $settled "writer $wn, want $writer at $epoch; $(($Three | ForEach-Object { "$_=$(Role $_)" }) -join ' ')"
        $miss = @(); if ($wn) { $miss = MissingOn $wn $J $acked }
        Assert "$($row.name): every write acknowledged before the kill is on the writer" ($acked.Count -ge 2 -and $miss.Count -eq 0) "acked $($acked.Count), missing $($miss -join ',')"
        $p = Projects $S.K.id
        $runningOn = @($p.Values | Where-Object { $_ -like "* running" } | ForEach-Object { $_.Split(" ")[0] } | Select-Object -Unique)
        Assert "$($row.name): no project runs on two nodes" ($runningOn.Count -le 1) ($runningOn -join ",")
        $rowsRun = StopRows "n10-$i"
        WaitUntil 600 { ProjectOn $S.K.id $S.ids[$writer] } 5000 | Out-Null
        AssertRows "$($row.name): every confirmed row is there ($rowsRun inserted in this row)" $S.K
        $okw = WaitUntil 60 { (Upload $J "after-$i.txt" "after" "lb").code -eq 200 } 2000
        Assert "$($row.name): a write through HAProxy succeeds" $okw
        foreach ($n in $Three) { Release $n }
    }
    if ((WriterNode) -ne "w") {
        $cur = WriterNode
        WaitUntil 240 { (Settled $cur ([int64](Status $cur).epoch)) -and (Promotable $cur "w") } 3000 | Out-Null
        SwitchTo $cur "w" | Out-Null
        WaitUntil 180 { Settled "w" ([int64](Status "w").epoch) } 2000 | Out-Null
    }
    Assert "w is the writer after the kill rows" ((Role "w") -eq "writer")
    Assert "the container project runs on w after the kill rows" (WaitUntil 300 { ProjectOn $S.K.id $S.ids.w } 5000) (((Projects $S.K.id).GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ", ")
    return $true
}

function Step11 {
    $p = Join-Path $work "big.bin"
    if (-not (Test-Path $p) -or (Get-Item $p).Length -ne 300MB) {
        $rng = New-Object Random 11
        $fs = [IO.File]::Create($p)
        $buf = New-Object byte[] (1MB)
        for ($i = 0; $i -lt 300; $i++) { $rng.NextBytes($buf); $fs.Write($buf, 0, $buf.Length) }
        $fs.Close()
    }
    $job = Start-Job -ScriptBlock {
        param($bundle, $port, $jar, $file, $base)
        & curl.exe -s -w "`n%{http_code}" --max-time 600 --cacert $bundle --ssl-no-revoke --connect-to "::127.0.0.1:$port" `
            -b $jar -F "files=@$file;filename=big.bin" "https://$base/api/sites"
    } -ArgumentList $bundle, $Nodes.w.https, (Jar "admin"), $p, $base
    $seen = Out { docker exec $Nodes.f.c sh -c "timeout 600 sh -c 'until ls /data/cluster/node/staging/*/* >/dev/null 2>&1; do sleep 0.05; done' && echo seen" }
    Out { docker kill -s KILL $Nodes.f.c } | Out-Null
    Assert "f is killed while its staging holds a part of the 300 MB file" ($seen -eq "seen") $seen
    $res = @(Receive-Job -Job $job -Wait)
    Remove-Job $job
    $code = "$($res[-1])".Trim()
    $id = ""; try { $id = (($res[0..($res.Count - 2)] -join "`n") | ConvertFrom-Json).id } catch {}
    Assert "the 300 MB site is created on the writer" ($code -eq "201" -and $id) "got $code"
    Out { docker start $Nodes.f.c } | Out-Null
    $S.big = $id
    Assert "after its restart f holds the same tree within 5 minutes" ($id -and (WaitEqual @("sites/$id") 300)) "site '$id': $($script:lastDiff)"
    Assert "f is back in the rotation" (WaitUntil 120 { (Health "f") -eq 200 })
    return $true
}

function Step12 {
    $A = $S.A
    Out { docker stop $Nodes.w.c } | Out-Null
    $t0 = Get-Date
    $stale = 60
    $bad = @()
    while (((Get-Date) - $t0).TotalSeconds -lt ($stale - 25)) {
        $c = (Req "GET" "$(View $A)/" @() "f" 10).code
        if ($c -ne 200) { $bad += "{0:F0}s:{1}" -f ((Get-Date) - $t0).TotalSeconds, $c }
        Start-Sleep -Seconds 5
    }
    Assert "without its writer, f serves content for the staleness limit less 25 s" ($bad.Count -eq 0) ($bad -join " ")
    $out = WaitUntil ($stale + 15 - [int]((Get-Date) - $t0).TotalSeconds) { (Health "f") -eq 503 -and (Req "GET" "$(View $A)/" @() "f" 10).code -eq 503 } 1000
    $secs = ((Get-Date) - $t0).TotalSeconds
    Assert "then f leaves the rotation and refuses content within the staleness limit plus 15 s" $out ("{0:F0} s after the stop" -f $secs)
    Measure-Note "staleness: f out of rotation" ("{0:F0} s after the writer stopped (limit 60 s)" -f $secs)
    Out { docker start $Nodes.w.c } | Out-Null
    $t1 = Get-Date
    # A follower asks a vanished writer again after a wait that doubles up
    # to a minute, so it is back within that minute plus a poll round.
    $back = WaitUntil 90 { (Health "f") -eq 200 } 1000
    $backSecs = ((Get-Date) - $t1).TotalSeconds
    Measure-Note "staleness: f back in rotation" ("{0:F0} s after the writer started again" -f $backSecs)
    Assert "f is back in the rotation within 90 s of the writer's start" $back ("{0:F0} s" -f $backSecs)
    WaitUntil 120 { (Health "w") -eq 200 } | Out-Null
    return $true
}

function Step13 {
    $A = $S.A; $C = $S.C; $K = $S.K
    $eW = [int64](Status "w").epoch
    Assert "t replicates before the partition" (WaitReplicating $K.id @("t") 600) (DbState $K.id "t")
    AddRows $K 5 | Out-Null
    $before = @(Confirmed)
    Start-Sleep -Seconds 5
    Out { docker network disconnect sbc-cluster $Nodes.w.c } | Out-Null
    $t0 = Get-Date
    $r1 = Upload $A "lost-a.txt" "written on w alone" "w"
    $r2 = Upload $C "lost-c.txt" "written on w alone" "w"
    Assert "cut off from the cluster, w still takes writes on its own port" ($r1.code -eq 200 -and $r2.code -eq 200) "got $(Got $r1) $(Got $r2)"
    $aloneFrom = [int](NextBlock)
    $alone = Req "GET" "$(View $K)/rows/add?n=$($aloneFrom + 1)" @() "w" 30
    Assert "cut off, w's database still takes a row" ($alone.code -eq 200) "got $(Got $alone): $($alone.body)"
    # The operator's confirmation that w is gone: the distributor stops
    # sending to it.
    HaCmd "disable server sitebin_https/w" | Out-Null
    HaCmd "disable server sitebin_http/w" | Out-Null
    Assert "HAProxy takes w out on the operator's word" (WaitUntil 10 { (HaState "w") -like "MAINT*" }) (HaState "w")
    $wait = 61; if ($Long) { $wait = 330 }
    Say "the partition lasts $wait s before the promotion"
    while (((Get-Date) - $t0).TotalSeconds -lt $wait) { Start-Sleep -Seconds 5 }
    if ($Long) {
        $m = WaitUntil 60 { (Mails "[sitebin cluster] f cannot reach the writer w for 5 minutes").Count -ge 1 } 5000
        Assert "f mails that it cannot reach the writer for 5 minutes" $m
    }
    $sinceP = Stamp
    $r = ClusterCli "t" @("promote", "--accept-loss", "--confirm", "w")
    Assert "promote --accept-loss on t is taken" ($r.code -eq 0 -or (Role "t") -eq "writer") $r.out
    Assert "promote names the database as one that starts from t's replica" ($r.out -match "start from this node's replica: [^\r\n]*$($K.id)/db") $r.out
    $ok = WaitUntil 120 { (Role "t") -eq "writer" -and [int64](Status "t").epoch -eq ($eW + 1) } 2000
    Assert "t is the writer of the next epoch" $ok "t=$(Role 't') epoch $((Status 't').epoch)"
    # HAProxy takes a node back after two good checks a second apart (rise
    # 2): it sends f visitors up to 2 s after f's own /serve answers 200, and
    # until f or t is UP there, a connection through it finds no server.
    Assert "f follows t and is back in the rotation, HAProxy's too" (WaitUntil 120 { (Role "f") -eq "follower" -and [int64](Status "f").epoch -eq ($eW + 1) -and (Health "f") -eq 200 -and (HaState "f") -eq "UP" } 2000) "f's /serve $(Health 'f'), HAProxy $(HaState 'f')"
    $r = Upload $A "after-promotion.txt" "on t" "lb"
    Assert "a write through HAProxy lands on t" ($r.code -eq 200 -and (WaitUntil 30 { HasFile "t" "sites/$($A.id)/files/after-promotion.txt" })) "got $(Got $r)"
    Out { docker network connect --ip $Nodes.w.clu --alias cluster-w sbc-cluster $Nodes.w.c } | Out-Null
    $ok = WaitUntil 180 { (Role "w") -eq "follower" -and [int64](Status "w").epoch -eq ($eW + 1) } 3000
    Assert "the returning writer starts again as a follower" $ok "w=$(Role 'w')"
    Assert "the container project runs on t, once w has stopped its own" (WaitUntil 420 { ProjectOn $K.id $S.ids.t } 5000) (((Projects $K.id).GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }) -join ", ")
    $ga = Dx "sbc-w" "ls -d /data/cluster/diverged/*/units/sites/$($A.id) 2>/dev/null"
    $gc = Dx "sbc-w" "ls -d /data/cluster/diverged/*/units/sites/$($C.id) 2>/dev/null"
    Assert "w set aside both sites it changed alone" ($ga -and $gc) "a '$ga' c '$gc'"
    Assert "the cluster serves t's versions (w's lone writes are not served)" ((Req "GET" "$(View $A)/lost-a.txt" @() "lb" 15).code -eq 404 -and -not (HasFile "w" "sites/$($A.id)/files/lost-a.txt") -and (WaitEqual @("sites/$($A.id)", "sites/$($C.id)") 120))
    $cj = Req "GET" "https://$base/account/api/admin/cluster" @("-b", (Jar "admin"))
    $o = $null; try { $o = $cj.body | ConvertFrom-Json } catch {}
    $asides = @(); if ($o) { $asides = @($o.set_aside) }
    Assert "the console lists the set-aside" ($asides.Count -ge 1) $cj.body
    Assert "the console's hot copies do not name the container site" ($o -and -not (($o.hot_copies | ConvertTo-Json -Depth 5) -match $K.id)) "$($o.hot_copies | ConvertTo-Json -Depth 5)"
    Assert "the database started from t's replica" (LogHas "t" "a database was taken over from its replica" $sinceP)
    AssertRows "every row confirmed before the partition is there" $K $before
    $held = SiteRows $K
    Assert "the row w took alone is not there" ($null -ne $held -and $held -notcontains "$($aloneFrom + 1)")
    Assert "the returned writer makes its replica anew" ((WaitReplicating $K.id @("w") 900) -and (Clones "w" $K.id $sinceP) -ge 1) "$(DbState $K.id 'w'), copies $(Clones 'w' $K.id $sinceP)"
    $m = WaitUntil 120 { (Mails "[sitebin cluster] w set aside changes after it returned").Count -eq 1 } 5000
    Assert "one mail says w set aside changes after it returned" $m "found $((Mails '[sitebin cluster] w set aside changes after it returned').Count)"
    HaCmd "enable server sitebin_https/w" | Out-Null
    HaCmd "enable server sitebin_http/w" | Out-Null
    WaitUntil 240 { Promotable "t" "w" } 3000 | Out-Null
    SwitchTo "t" "w" | Out-Null
    $ok = WaitUntil 180 { Settled "w" ($eW + 2) } 2000
    Assert "switch back to w: w is the writer again" $ok "w=$(Role 'w') t=$(Role 't')"
    Assert "the container project runs on w again" (WaitUntil 300 { ProjectOn $K.id $S.ids.w } 5000)
    return $true
}

function Step14 {
    Out { docker stop $Nodes.f.c $Nodes.t.c } | Out-Null
    Out { docker restart $Nodes.w.c } | Out-Null
    $ok = WaitUntil 120 { (Role "w") -eq "pending" } 2000
    Assert "a returning writer that reaches nobody is pending" $ok "role $(Role 'w')"
    $b = Out { docker exec $Nodes.w.c sitebin backup /tmp/refused.tar.gz }
    $code = $LASTEXITCODE
    Assert "sitebin backup on a pending node is refused" ($code -ne 0) "exit $code $b"
    $r = ClusterCli "w" @("resume", "--yes")
    Say "resume: $($r.out -replace "`n", ' / ')"
    Assert "after resume w is the writer" (WaitUntil 120 { (Role "w") -eq "writer" } 2000) "role $(Role 'w')"
    Out { docker start $Nodes.f.c $Nodes.t.c } | Out-Null
    Assert "f and t follow w again" (WaitUntil 180 { Settled "w" ([int64](Status "w").epoch) } 2000) "f=$(Role 'f') t=$(Role 't')"
    Assert "f is back in the rotation" (WaitUntil 120 { (Health "f") -eq 200 })
    return $true
}

function Step15 {
    Out { docker rm -f $Nodes.t.c } | Out-Null
    Assert "t is re-created from the older image on its own data" (StartNode "t" $OldImage)
    # "sitebin 1.1.0 (enterprise edition, ...)": the images' own versions, so
    # that the older one can be any release.
    $v = @($OldImage, $Image | ForEach-Object { ((Out { docker run --rm --entrypoint sitebin $_ version }) -split " ")[1] })
    $why = "version $($v[0]) is older than the writer's $($v[1])"
    Say $why
    $ok = WaitUntil 120 {
        $sx = Status "w"
        if (-not $sx) { return $false }
        $t = @($sx.nodes | Where-Object { $_.name -eq "t" })
        return ($t.Count -eq 1 -and $t[0].contact.currency -and $t[0].contact.currency.promotable -eq $false -and (@($t[0].contact.currency.reasons) -join ";").Contains($why))
    } 2000
    Assert "the older node is not promotable, for its version" $ok (ClusterCli "w" @("status", "--json")).out
    $r = ClusterCli "w" @("switch", "t")
    Assert "a switch to the older node is refused with that reason" ($r.code -ne 0 -and $r.out.Contains($why)) $r.out
    Out { docker network disconnect sbc-cluster $Nodes.w.c } | Out-Null
    Start-Sleep -Seconds 61
    $r = ClusterCli "t" @("promote", "--accept-loss", "--confirm", "w")
    Assert "promote on the older node is refused for its version, not for the writer's contact" ($r.code -ne 0 -and $r.out.Contains($why)) $r.out
    Out { docker network connect --ip $Nodes.w.clu --alias cluster-w sbc-cluster $Nodes.w.c } | Out-Null
    Assert "w stays the writer" (WaitUntil 120 { (Role "w") -eq "writer" -and (Role "t") -eq "follower" } 2000)
    $A = $S.A
    $r = Upload $A "for-the-old-node.txt" "synced"
    # When the versions differ in what a node must know to serve a site, the
    # older one says so in its log, applies nothing and leaves the rotation.
    if ((Out { docker logs $Nodes.t.c }).Contains("serving format is newer than this binary's")) {
        Say "the writer's serving format is newer than the older node's"
        $ok = WaitUntil 60 { (@((Status "w").nodes | Where-Object { $_.name -eq "t" })[0].contact.currency.reasons -join ";") -match "serving format \d+ is older than the writer's \d+; update this node" } 2000
        Assert "the writer's status says to update the older node" $ok (ClusterCli "w" @("status", "--json")).out
        Assert "the older node applies nothing" ($r.code -eq 200 -and (WaitEqual @("sites/$($A.id)") 60 @("w", "f")) -and -not (HasFile "t" "sites/$($A.id)/files/for-the-old-node.txt")) $script:lastDiff
    } else {
        Assert "the older node keeps syncing" ($r.code -eq 200 -and (WaitEqual @("sites/$($A.id)") 60)) $script:lastDiff
    }
    Out { docker rm -f $Nodes.t.c } | Out-Null
    # A released node has no replicas: it copies the database as files. One on
    # 1.2 reads an older serving format and takes nothing over from this writer.
    # Neither is a target.
    $since = Stamp
    Assert "t is re-created from the released node's image" (StartNode "t" $ReleasedImage)
    Assert "t follows again" (WaitUntil 120 { (Role "t") -eq "follower" } 2000)
    $r = Upload $A "beside-the-released-node.txt" "new"
    if (OldFormat "t" $since) {
        Assert "the released node takes nothing over" ($r.code -eq 200 -and -not (HasFile "t" "sites/$($A.id)/files/beside-the-released-node.txt")) "got $(Got $r)"
    } else {
        Assert "the released node goes on syncing" ($r.code -eq 200 -and (WaitEqual @("sites/$($A.id)") 60)) $script:lastDiff
        Assert "and copies the database as files" (WaitUntil 600 { DbComplete "t" $S.K.id } 5000)
    }
    $r = ClusterCli "w" @("switch", "t")
    Assert "a switch to it is refused" ($r.code -ne 0 -and (Role "w") -eq "writer") $r.out
    Out { docker rm -f $Nodes.t.c } | Out-Null
    Assert "t is re-created from the current image" (StartNode "t" $Image)
    Assert "t follows again, and replicates the database anew" ((WaitUntil 120 { (Role "t") -eq "follower" } 2000) -and (WaitReplicating $S.K.id @("t") 900)) (DbState $S.K.id "t")
    Assert "and has what it missed" (WaitEqual @("sites/$($A.id)") 120) $script:lastDiff
    return $true
}

function Step16 {
    $A = $S.A
    $agentArgs = @("run", "-d", "--name", "sbc-agent-w", "--network", "none", "--user", "0", "-v", "sbc-host:/host", "-v", "sbc-sock-w:/run/sitebin-agent",
        "-v", "sbc-backups:/backups", "-v", "${workD}:/cfg:ro", "-v", "/var/run/docker.sock:/var/run/docker.sock", "--entrypoint", "/usr/bin/sitebin", $Image,
        "agent", "-data", "/host/w", "-source", "dir", "-dir", "/backups", "-backup-now", "sh /cfg/backup-now.sh", "-container", $Nodes.w.c, "-state", "/host/agent-state-w")
    Out { docker rm -f sbc-agent-w sbc-agent-f } | Out-Null
    Out { docker @agentArgs } | Out-Null
    Assert "an agent runs beside w" (WaitUntil 30 { (Out { docker logs sbc-agent-w }).Contains("sitebin agent up") })
    $before = Dx "sbc-w" "cat /data/sites/$($A.id)/files/index.html"
    $b = Out { docker exec sbc-agent-w sh /cfg/backup-now.sh }
    Assert "backup-now writes a snapshot of w" ($LASTEXITCODE -eq 0) $b
    # The archive just written: a kept cluster has older ones, which hold
    # other sites.
    $made = "$(Out { docker exec sbc-agent-w sh -c 'ls /backups | grep ^hourly | sort | tail -n 1' })".Trim() -replace '\.tar\.gz$', ''
    # backup-now runs `sitebin backup` as root. Its change note must still be
    # one w's server, which runs as the container's user, can list and drain.
    $drained = WaitUntil 15 { $x = Dx "sbc-w" "ls -A /data/cluster/inbox 2>&1; echo rc=`$?"; ($x -match 'rc=0') -and -not ($x -match '\.json') }
    Assert "a backup run as root leaves its change note to w's user, whose server drains it" $drained (Dx "sbc-w" "ls -lan /data/cluster/inbox 2>&1")
    $r = Upload $A "index.html" "<h1>changed after the snapshot $(Get-Random)</h1>"
    $late = "after-snapshot-$(Get-Random).txt"
    $r2 = Upload $A $late "gone after the restore"
    Assert "a site changes after the snapshot" ($r.code -eq 200 -and $r2.code -eq 200 -and (WaitEqual @("sites/$($A.id)") 60)) $script:lastDiff
    $eW = [int64](Status "w").epoch
    # The agent indexes a new archive within a minute; the console lists it
    # by its name (hourly-<time>).
    $script:snap = ""
    WaitUntil 150 {
        $x = Req "GET" "https://$base/account/api/admin/backups" @("-b", (Jar "admin"))
        if ($made -and $x.body.Contains("""$made""")) { $script:snap = $made; return $true }
        return $false
    } 5000 | Out-Null
    $snap = $script:snap
    Assert "the operator sees the snapshot" ($snap -ne "") ((Req "GET" "https://$base/account/api/admin/backups" @("-b", (Jar "admin"))).body)
    # f stands still for the restore, its replica container runs on: whatever
    # removes it meanwhile is w's restore. t stays, because a restored writer
    # starts only once another node answers it.
    Assert "f and t replicate before the restore" (WaitReplicating $S.K.id @("f", "t") 600)
    $others = @(ReplicaContainers $S.K.id $S.ids.f)
    $otherIds = @($others | ForEach-Object { Out { docker inspect -f "{{.Id}}" $_ } })
    $csrf = Csrf "admin"
    Out { docker stop $Nodes.f.c } | Out-Null
    $r = Req "POST" "https://$base/account/admin/backups/restore" @("-b", (Jar "admin"), "-H", "X-Sitebin-UI: json", "--data-urlencode", "csrf=$csrf", "--data-urlencode", "snapshot=$snap", "--data-urlencode", "confirm=restore")
    Assert "the instance restore is accepted" ($r.code -eq 202) "got $(Got $r): $($r.body)"
    $state = ""
    WaitUntil 400 {
        $x = Req "GET" "https://$base/account/api/admin/backups" @("-b", (Jar "admin")) "lb" 20
        try { $script:rs = ($x.body | ConvertFrom-Json).status.restore.state } catch { $script:rs = "" }
        return ($script:rs -in "done", "failed", "rolled-back")
    } 5000 | Out-Null
    Assert "the instance restore is done" ($script:rs -eq "done") "state $($script:rs)"
    $stillIds = @($others | ForEach-Object { Out { docker inspect -f "{{.Id}}" $_ } })
    Assert "the restore of w leaves the replica of another node on the same engine" ($others.Count -eq 1 -and ($stillIds -join ",") -eq ($otherIds -join ",")) "before $($otherIds -join ',') after $($stillIds -join ',')"
    Out { docker start $Nodes.f.c } | Out-Null
    $ok = WaitUntil 180 { (Role "w") -eq "writer" -and [int64](Status "w").epoch -eq ($eW + 1) } 2000
    Assert "w comes back as the writer of the next epoch" $ok "w=$(Role 'w') epoch $((Status 'w').epoch)"
    $hist = Dx "sbc-w" "cat /data/cluster/cluster.json"
    $kind = ""; try { $kind = @(($hist | ConvertFrom-Json).history)[-1].kind } catch {}
    Assert "the new epoch's history entry is a restore" ($kind -eq "restore") "kind '$kind'"
    Assert "f and t reset to w's restored tree" (WaitEqual @("sites/$($A.id)", "sites", "accounts") 300) $script:lastDiff
    Assert "the change made after the snapshot is gone everywhere" ((Dx "sbc-f" "cat /data/sites/$($A.id)/files/index.html") -eq $before -and -not (HasFile "t" "sites/$($A.id)/files/$late"))
    # A restore of the container site alone, with replicas on f and t.
    $r = Api $S.K "POST" "/backups/$snap/restore"
    Assert "a restore of the container site is accepted" ($r.code -in 200, 202) "got $(Got $r): $($r.body)"
    $st = WaitStatus $S.K @("running", "error")
    Assert "the restored site runs and answers" ($st.status -eq "running" -and (WaitUntil 300 { $null -ne (SiteRows $S.K) } 5000)) "$($st.status): $($st.message)"
    Assert "f and t replicate the restored database" (WaitReplicating $S.K.id @("f", "t") 900) "f=$(DbState $S.K.id 'f') t=$(DbState $S.K.id 't')"
    # An agent pointed at f's folder refuses: f is no writer.
    $agentF = @("run", "-d", "--name", "sbc-agent-f", "--network", "none", "--user", "0", "-v", "sbc-host:/host", "-v", "sbc-sock-f:/run/sitebin-agent",
        "-v", "sbc-backups:/backups", "-v", "${workD}:/cfg:ro", "--entrypoint", "/usr/bin/sitebin", $Image,
        "agent", "-data", "/host/f", "-source", "dir", "-dir", "/backups", "-backup-now", "sh /cfg/backup-now.sh", "-container", $Nodes.f.c, "-state", "/host/agent-state-f")
    Out { docker @agentF } | Out-Null
    WaitUntil 30 { (Out { docker logs sbc-agent-f }).Contains("sitebin agent up") } | Out-Null
    $c = Out { docker run --rm --user 0 -v sbc-sock-f:/run/sitebin-agent $Curl -s -o /dev/null -w "%{http_code}" -X POST --unix-socket /run/sitebin-agent/agent.sock http://agent/v1/backup-now }
    Assert "backup-now against an agent on f's folder answers 409" ($c -eq "409") "got $c"
    Out { docker rm -f sbc-agent-w sbc-agent-f } | Out-Null
    # The restored database is the one of the snapshot: what is confirmed
    # from here on starts with what it holds.
    $st = WaitStatus $S.K @("running", "error")
    WaitUntil 300 { $script:restored = SiteRows $S.K; $null -ne $script:restored } 5000 | Out-Null
    Assert "the container site answers after the restore" ($null -ne $script:restored) "$($st.status): $($st.message)"
    $S.rows = (@($script:restored) -join ",")
    AddRows $S.K 3 | Out-Null
    Assert "f and t replicate again after the restore" (WaitReplicating $S.K.id @("f", "t") 900) "f=$(DbState $S.K.id 'f') t=$(DbState $S.K.id 't')"
    return $true
}

# StopSeconds: how long node n's container took to end since $since, from
# the line its server logs at the signal, both by the engine's clock.
function StopSeconds([string]$n, [string]$since) {
    $at = LogTime $n "shutting down (signal)" $since
    $fin = (Out { docker inspect -f "{{.State.FinishedAt}}" $Nodes[$n].c }) -replace "(\.\d{1,7})\d*", '$1'
    if (-not $at) { return -1 }
    try { return ([DateTime]::Parse($fin).ToUniversalTime() - $at).TotalSeconds } catch { return -1 }
}
# DrainLog reads a drainlog.sh log: HAProxy's states of the node as runs, and
# the connections HAProxy gave it and the other node while it drained (from
# the second NOLB sample on: the first may hold a connection of its second).
function DrainLog([string]$file) {
    $runs = @(); $last = ""; $n = 0; $own = @(); $other = @()
    foreach ($l in (Get-Content (Join-Path $work $file) -ErrorAction SilentlyContinue)) {
        $p = $l.Trim().Split(" ")
        if ($p.Count -lt 3) { continue }
        if ($p[0] -eq $last) { $n++ } else { if ($last) { $runs += "$last x$n" }; $last = $p[0]; $n = 1 }
        if ($p[0] -like "NOLB*" -and $n -ge 2) { $own += [int64]$p[1]; $other += [int64]$p[2] }
    }
    if ($last) { $runs += "$last x$n" }
    $r = @{ runs = ($runs -join " > "); samples = $own.Count; own = 0; other = 0 }
    if ($own.Count) { $r.own = $own[-1] - $own[0]; $r.other = $other[-1] - $other[0] }
    return $r
}
# Download reads what dl.sh wrote: ok when every byte came, and with $sha the
# right ones.
function Download([string]$file, [int64]$bytes, [string]$sha = "") {
    WaitUntil 160 { Test-Path (Join-Path $work $file) } 1000 | Out-Null
    $o = ""; try { $o = ([IO.File]::ReadAllText((Join-Path $work $file))).Trim() } catch { }
    $p = @($o -split " ")
    if ($p.Count -lt 5) { return @{ ok = $false; text = "no result: $o" } }
    $text = "status {0}, {1} of {2} bytes, curl exit {3} after {4} s" -f $p[0], $p[1], $bytes, $p[2], $p[3]
    if ($sha) { $text += ", SHA-256 $(if ($p[4] -eq $sha) { 'right' } else { 'wrong' })" }
    return @{ ok = ($p[0] -eq "200" -and [int64]$p[1] -eq $bytes -and $p[2] -eq "0" -and (-not $sha -or $p[4] -eq $sha)); text = $text }
}

# RestartWhileOpen restarts node n with the downloads outs ("file" or
# "file=option for curl") open on it (dlrestart.sh). ok says that HAProxy held
# as many connections there, ran how many seconds the first had run by then.
function RestartWhileOpen([string]$n, [string]$other, [string]$url, [string]$rate, [string[]]$outs) {
    $o = HostDocker (@("exec", "sbc-dind", "sh", "/e2e/work/dlrestart.sh", $n, $other, $url, $rate) + $outs)
    if ($o -notmatch '^(\d+) ([\d.]+)$') { return @{ ok = $false; ran = -1; text = $o } }
    $ran = [double]::Parse($Matches[2], [Globalization.CultureInfo]::InvariantCulture)
    return @{ ok = ([int]$Matches[1] -ge $outs.Count); ran = $ran; text = ("HAProxy held {0} connections on {1}, {2:F1} s after the first download was started" -f $Matches[1], $n, $ran) }
}

# The node that is restarted must be the one that holds the downloads, or
# they prove nothing: t, whose serving switch step 9 turned on, leaves the
# rotation for this step, and HAProxy sends no new connection to the other
# node of the two while they are opened. A node without a planned end closes
# its health listener at the signal, so that HAProxy marks it down and cuts
# them within 2 s.
function Step17 {
    $bigBytes = 8MB; $midBytes = 2560KB
    $J = NewSite "admin" @{ "index.html" = "journal" }
    $R = NewSite "admin" @{ "index.html" = "still here" }
    $B = NewSite "admin" @{ "big.txt" = ("x" * $bigBytes); "mid.txt" = ("y" * $midBytes) }
    $raw = New-Object byte[] 18MB
    (New-Object Random 17).NextBytes($raw)
    $tail = [Convert]::ToBase64String($raw) # 24 MiB
    $tailSha = [BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash([Text.Encoding]::ASCII.GetBytes($tail))).Replace("-", "").ToLower()
    $T = NewSite "admin" @{ "tail.txt" = $tail }
    Assert "the sites for the planned restarts are created" ($J.ok -and $R.ok -and $B.ok -and $T.ok) "$($J.code) $($R.code) $($B.code) $($T.code)"
    Assert "f holds them" (WaitEqual @("sites/$($J.id)", "sites/$($R.id)", "sites/$($B.id)", "sites/$($T.id)") 60) $script:lastDiff
    $tServed = (Health "t") -eq 200
    ClusterCli "w" @("serve", "off", "t") | Out-Null
    Assert "t is out of the rotation" (WaitUntil 30 { (Health "t") -eq 503 -and (HaState "t") -eq "DOWN" }) "serve $(Health 't'), HAProxy $(HaState 't')"
    $both = { (Health "w") -eq 200 -and (Health "f") -eq 200 -and (HaState "w") -eq "UP" -and (HaState "f") -eq "UP" }
    Assert "w and f are both in rotation" (WaitUntil 180 $both) "w $(HaState 'w'), f $(HaState 'f')"
    foreach ($f in "p17-h2.out", "p17-h1.out", "p17-tail.out", "p17-w.out", "dr17.log", "dr17.stop", "r17.log", "r17.stop", "w17.log", "w17.stop", "dr17w.log", "dr17w.stop", "own17.log", "own17.stop", "own17.log.end",
        "p17-h2.out.log", "p17-h1.out.log", "p17-tail.out.log", "p17-w.out.log") {
        Remove-Item (Join-Path $work $f) -ErrorAction SilentlyContinue
    }

    # A follower restarts while two downloads are open on it (HTTP/2 and
    # HTTP/1.1, 42 s each: longer than Caddy is given without a grace), and
    # visitors come and go. The downloads must have most of their time to go at
    # the signal, or f is right to end after the lead.
    Out { docker exec -d sbc-haproxy sh /work/drainlog.sh f w /work/dr17.log /work/dr17.stop } | Out-Null
    Out { docker exec -d sbc-helper sh /work/readloop.sh "$(View $R)/" 0.1 /work/r17.log /work/r17.stop } | Out-Null
    WaitUntil 15 { @(Get-Content (Join-Path $work "r17.log") -ErrorAction SilentlyContinue).Count -ge 5 } 500 | Out-Null
    $since = Stamp
    $r1 = RestartWhileOpen "f" "w" "$(View $B)/big.txt" "200k" @("p17-h2.out=--http2", "p17-h1.out=--http1.1")
    Assert "both downloads are open on f before its restart" ($r1.ok -and $r1.ran -le 15) $r1.text
    $took = StopSeconds "f" $since
    $h2 = Download "p17-h2.out" $bigBytes; $h1 = Download "p17-h1.out" $bigBytes
    Measure-Note "a follower's planned restart, a download open on it (HTTP/2)" $h2.text
    Measure-Note "a follower's planned restart, a download open on it (HTTP/1.1)" $h1.text
    Measure-Note "a follower's planned restart with downloads open" ("ended {0:F1} s after the signal" -f $took)
    Assert "a download over HTTP/2 survives the planned restart of its node" $h2.ok $h2.text
    Assert "a download over HTTP/1.1 survives the planned restart of its node" $h1.ok $h1.text
    $back = WaitUntil 120 { (Health "f") -eq 200 -and (HaState "f") -eq "UP" }
    New-Item -ItemType File (Join-Path $work "dr17.stop"), (Join-Path $work "r17.stop") -Force | Out-Null
    WaitUntil 60 { Test-Path (Join-Path $work "r17.log.end") } | Out-Null
    $d = DrainLog "dr17.log"
    Measure-Note "HAProxy's states of f during its planned restart" "$($d.runs); while it drained f got $($d.own) new connections, w $($d.other)"
    Assert "HAProxy soft-stops f (NOLB) while the downloads finish" ($d.samples -ge 10) $d.runs
    Assert "new visitors get w while f drains, and none gets f" ($d.samples -ge 10 -and $d.own -eq 0 -and $d.other -gt 0) "f $($d.own), w $($d.other)"
    $reads = @(Get-Content (Join-Path $work "r17.log") | Where-Object { $_ })
    $failed = @($reads | Where-Object { -not $_.StartsWith("200 ") })
    Measure-Note "reads during f's planned restart" "$($reads.Count), failed $($failed.Count)"
    Assert "no read fails during f's planned restart" ($reads.Count -gt 20 -and $failed.Count -eq 0) "reads $($reads.Count), failed $($failed.Count): $($failed[0..4] -join '; '); HAProxy: $(HaAbnormal $since)"
    Assert "f is back in the rotation" $back "serve $(Health 'f'), HAProxy $(HaState 'f')"

    # f restarts with one download open on it, over HTTP/1.1. Its server is
    # done with the answer as soon as the kernel took the last byte, some
    # megabytes before the client has it, and nothing else that is open keeps
    # f up: only the wait for the client does. The file is larger than what
    # HAProxy and the client hold between them, about 10 MB here.
    $since = Stamp
    $r1 = RestartWhileOpen "f" "w" "$(View $T)/tail.txt" "400k" @("p17-tail.out=--http1.1")
    Assert "the download is open on f before its restart" ($r1.ok -and $r1.ran -le 15) $r1.text
    $took = StopSeconds "f" $since
    $dt = Download "p17-tail.out" $tail.Length $tailSha
    Measure-Note "a follower's planned restart, one HTTP/1.1 download open on it" "$($dt.text); it ended $("{0:F1}" -f $took) s after the signal"
    Assert "the client gets the end of an answer that f's server was done with" $dt.ok $dt.text
    Assert "f is back in the rotation after that" (WaitUntil 120 { (Health "f") -eq 200 -and (HaState "f") -eq "UP" }) "serve $(Health 'f'), HAProxy $(HaState 'f')"

    # With nothing open a node ends as soon as HAProxy had time to notice.
    # HAProxy sends f nothing new until the writer's download below is open.
    Out { docker exec -d sbc-helper sh /work/writeloop.sh $base $J.edit $J.pw p 0.2 /work/w17.log /work/w17.stop } | Out-Null
    WaitUntil 30 { (Gaps (Join-Path $work "w17.log")).acked.Count -ge 5 } 500 | Out-Null
    HaCmd "set server sitebin_https/f state drain" | Out-Null
    $since = Stamp
    Out { docker restart $Nodes.f.c } | Out-Null
    $took = StopSeconds "f" $since
    Measure-Note "a follower's planned restart with nothing open" ("ended {0:F1} s after the signal" -f $took)
    Assert "a node with nothing open ends within 15 s" ($took -ge 0 -and $took -le 15) ("{0:F1} s" -f $took)
    Assert "f serves again" (WaitUntil 120 { (Health "f") -eq 200 } 250) "serve $(Health 'f')"

    # The next node of a rolling restart goes as soon as f is back, before f
    # has told it so (a node reports once every 10 s, first as it starts).
    # It is the writer, which waits 15 s at most, since nobody can write until
    # it is back: a download of 12.8 s, open on it as it is asked to stop,
    # still ends. It must have 7 s to go then: a node that drains nothing is
    # cut after about 2 s, and what is on its way by then still arrives.
    Out { docker exec -d sbc-haproxy sh /work/drainlog.sh w f /work/dr17w.log /work/dr17w.stop } | Out-Null
    $since = Stamp
    $r1 = RestartWhileOpen "w" "f" "$(View $B)/mid.txt" "200k" @("p17-w.out")
    Assert "the download was open on w as it was asked to stop, with 7 s to go" ($r1.ok -and $r1.ran -le 5.8) $r1.text
    $took = StopSeconds "w" $since
    $dw = Download "p17-w.out" $midBytes
    Measure-Note "the writer's planned restart, a download open on it" "$($dw.text); it ended $("{0:F1}" -f $took) s after the signal"
    Assert "a short download survives the planned restart of the writer" $dw.ok $dw.text
    Assert "the writer ends within 25 s" ($took -ge 0 -and $took -le 25) ("{0:F1} s" -f $took)
    Assert "the writer does not take f for a node that serves nobody" (-not (LogHas "w" "no other node can take this node's visitors" $since))
    $wrote = WaitUntil 120 { (Health "w" "/writer") -eq 200 }
    Assert "w is the writer again, of the same epoch" ($wrote -and (Role "w") -eq "writer") "role $(Role 'w')"
    Start-Sleep -Seconds 5
    New-Item -ItemType File (Join-Path $work "w17.stop"), (Join-Path $work "dr17w.stop") -Force | Out-Null
    WaitUntil 90 { Test-Path (Join-Path $work "w17.log.end") } | Out-Null
    $d = DrainLog "dr17w.log"
    Measure-Note "HAProxy's states of w during its planned restart" "$($d.runs); while it drained w got $($d.own) new connections, f $($d.other)"
    Assert "HAProxy soft-stops w (NOLB) while the download finishes, and new visitors get f" ($d.samples -ge 3 -and $d.own -eq 0 -and $d.other -gt 0) "$($d.runs); w $($d.own), f $($d.other)"
    $g = Gaps (Join-Path $work "w17.log")
    $miss = MissingOn "w" $J @($g.acked | ForEach-Object { "p-$_.txt" })
    Assert "the writer's planned restart loses no acknowledged write" ($g.acked.Count -gt 5 -and $miss.Count -eq 0) "acked $($g.acked.Count), missing $($miss -join ',')"
    Measure-Note "longest gap between acknowledged writes over the writer's planned restart" ("{0:F1} s; refused {1}, cut {2}" -f $g.longest, (Refusals $g), $g.cut)

    # Each time the writer starts, f compares everything with it, and answers
    # meanwhile: w's Caddy may not listen yet, and there may be no third node.
    # On a cluster as small as this the comparison takes hundredths of a
    # second, so f itself is asked without a pause, and w starts five times.
    Out { docker exec -d sbc-helper sh /work/ownloop.sh "$(View $R)/" sbc-f /work/own17.log /work/own17.stop } | Out-Null
    $backs = 0
    foreach ($i in 1..5) {
        Out { docker restart $Nodes.w.c } | Out-Null
        if (WaitUntil 120 { (Health "w" "/writer") -eq 200 -and (Health "w") -eq 200 } 250) { $backs++ }
        Start-Sleep -Seconds 4
    }
    New-Item -ItemType File (Join-Path $work "own17.stop") -Force | Out-Null
    WaitUntil 30 { Test-Path (Join-Path $work "own17.log.end") } | Out-Null
    $own = @(Get-Content (Join-Path $work "own17.log") | Where-Object { $_ })
    $bad = @($own | Where-Object { $_ -ne "200 200" })
    Assert "the writer starts again five times" ($backs -eq 5) "$backs"
    Assert "f stays in rotation and answers every request while the writer starts again" ($own.Count -gt 200 -and $bad.Count -eq 0) "asked $($own.Count) times, not 200: $($bad.Count): $($bad[0..4] -join '; ')"
    if ($tServed) { ClusterCli "w" @("serve", "on", "t") | Out-Null }
    Api $B "DELETE" "" | Out-Null
    Api $T "DELETE" "" | Out-Null
    return $true
}

function Step18 {
    if (-not (Calm "a paused replica")) { return $false }
    $K = $S.K
    $rep = @(ReplicaContainers $K.id $S.ids.t)
    Assert "t has one replica container" ($rep.Count -eq 1) ($rep -join ",")
    Out { docker pause $rep[0] } | Out-Null
    StartRows $K "n18"
    $not = WaitUntil 300 { -not (Promotable "w" "t") } 5000
    Assert "with its replica paused, t is not promotable" $not (ClusterCli "w" @("status")).out
    $r = ClusterCli "w" @("switch", "t")
    Assert "a switch to t is refused, naming the site" ($r.code -ne 0 -and $r.out.Contains($K.id) -and (Role "w") -eq "writer") $r.out
    Out { docker unpause $rep[0] } | Out-Null
    Assert "unpaused, t is promotable again" (WaitUntil 600 { Promotable "w" "t" } 5000) (ClusterCli "w" @("status")).out
    StopRows "n18" | Out-Null
    AssertRows "every confirmed row is there" $K
    return $true
}

function Step19 {
    if (-not (Calm "a restarted follower and a killed database")) { return $false }
    $K = $S.K
    AddRows $K 3 | Out-Null
    $since = Stamp
    $db = @((Projects $K.id).Keys | Where-Object { $_ -match '-db($|\.)' })
    Assert "the database's container on the writer is found" ($db.Count -eq 1) (((Projects $K.id).Keys) -join ",")
    Out { docker restart $Nodes.f.c } | Out-Null
    Out { docker kill -s KILL $db[0] } | Out-Null
    # docker kill counts as a stop the operator made; if nothing brings the
    # container back, start it as a host's supervisor would.
    if (-not (WaitUntil 90 { Running $db[0] } 3000)) {
        Say "the killed database did not come back by itself"
        Out { docker start $db[0] } | Out-Null
    }
    Assert "both followers replicate again" (WaitReplicating $K.id @("f", "t") 900) "f=$(DbState $K.id 'f') t=$(DbState $K.id 't')"
    Assert "no follower made a new copy for it" ((Clones "f" $K.id $since) -eq 0 -and (Clones "t" $K.id $since) -eq 0) "f $(Clones 'f' $K.id $since), t $(Clones 't' $K.id $since)"
    AddRows $K 3 | Out-Null
    AssertRows "every confirmed row is there" $K
    return $true
}

function Step20 {
    if (-not (Calm "a compose file that does not parse")) { return $false }
    $K = $S.K
    $M = NewContainerSite $OtherCompose $false
    Assert "a second container site is created" ($null -ne $M)
    if (-not $M) { return $false }
    Assert "it runs on w" (WaitUntil 600 { ProjectOn $M.id $S.ids.w } 5000)
    AddRows $K 3 | Out-Null
    $r = PutCompose $K "services: ["
    Assert "the broken compose file is saved" ($r.code -eq 200) "got $(Got $r): $($r.body)"
    Start-Sleep -Seconds 20
    Measure-Note "the site with the broken compose file" (ContainerState $K).status
    WaitUntil 600 { Promotable "w" "t" } 5000 | Out-Null
    $out = SwitchTo "w" "t"
    Assert "the switchover to t works" (WaitUntil 300 { (Role "t") -eq "writer" } 2000) $out
    Assert "the other site's project runs on the new writer" (WaitUntil 600 { ProjectOn $M.id $S.ids.t } 5000) (((Projects $M.id).Values) -join ",")
    $r = PutCompose $K (FixtureCompose)
    Assert "the compose file is saved again" ($r.code -eq 200) "got $(Got $r)"
    $st = WaitStatus $K @("running")
    Assert "the site runs on t" ($st.status -eq "running") "$($st.status): $($st.message)"
    AssertRows "every confirmed row is there" $K
    Api $M "DELETE" "" | Out-Null
    Assert "w is the writer again" (SwitchHome)
    return $true
}

function Step21 {
    if (-not (Calm "a database taken out of the compose file")) { return $false }
    $K = $S.K
    AddRows $K 3 | Out-Null
    # A database that takes a while to be copied back as files.
    $r = Req "GET" "$(View $K)/bulk?mb=300" @() "lb" 600
    Assert "the database is given 300 MB" ($r.code -eq 200) "got $(Got $r): $($r.body)"
    Assert "both followers have it" (WaitReplicating $K.id @("f", "t") 900)
    $r = PutCompose $K (ComposeWithoutDb (FixtureCompose))
    Assert "the service db is taken out of the compose file" ($r.code -eq 200) "got $(Got $r)"
    WaitUntil 60 { (Dx $Nodes.f.c "grep -c mysql-8.4 /data/sites/$($K.id)/meta.json") -eq "0" } 200 | Out-Null
    Out { docker network disconnect sbc-cluster $Nodes.w.c } | Out-Null
    $back = DbComplete "f" $K.id
    Assert "the files were not back on f when w was cut off" (-not $back) "set-up: they arrived first"
    HaOut "w" $true
    Start-Sleep -Seconds 61
    # Only now: w was still at work on the compose file when it was cut off.
    Aside "w" $true
    $r = ClusterCli "f" @("promote", "--accept-loss", "--confirm", "w")
    Assert "f is promoted" (WaitUntil 180 { (Role "f") -eq "writer" } 2000) $r.out
    # The load balancer takes a moment to see the new writer.
    $script:put = $null
    $saved = WaitUntil 120 { $script:put = PutCompose $K (FixtureCompose); $script:put.code -eq 200 } 1000
    Assert "the service db is in the compose file again" $saved "got $(Got $script:put)"
    Start-Sleep -Seconds 120
    $st = ContainerState $K
    $miss = @(); if ($st.status -eq "running") { $miss = MissingRows $K (Confirmed) }
    Measure-Note "database back in the compose file before its files were" "$($st.status): $($st.message)"
    Assert "the project does not start on an empty database" ($st.status -ne "running" -or $miss.Count -eq 0) "status $($st.status), missing $($miss.Count) rows"
    Assert "w is back as a follower" (Rejoin "w")
    return (FreshApp)
}

function Step22 {
    if (-not (Calm "a node with the files beside two with replicas")) { return $false }
    $K = $S.K
    $r = ClusterCli "t" @("replica", "off", $K.id)
    Assert "replicas of the site are off on t" ($r.code -eq 0) $r.out
    Assert "t copies the database as files, without a replica" ((WaitUntil 600 { (DbState $K.id "t") -eq "none" -and (DbComplete "t" $K.id) } 5000) -and @(ReplicaContainers $K.id $S.ids.t).Count -eq 0) "$(DbState $K.id 't')"
    AddRows $K 5 | Out-Null
    Start-Sleep -Seconds 30
    $rep = @(ReplicaContainers $K.id $S.ids.f)
    Assert "f has its replica" ($rep.Count -eq 1) ($rep -join ",")
    Out { docker pause $rep[0] } | Out-Null
    $since = Stamp
    Out { docker kill -s KILL $Nodes.w.c } | Out-Null
    Aside "w" $false
    HaOut "w" $true
    Start-Sleep -Seconds 61
    $r = ClusterCli "f" @("promote", "--accept-loss", "--confirm", "w")
    Assert "f is promoted" (WaitUntil 180 { (Role "f") -eq "writer" } 2000) $r.out
    $mid = WaitUntil 180 { (LogHas "f" "is being taken over from its replica" $since) -or (LogHas "f" "is stopped while its database is taken over" $since) } 1000
    Assert "f is in the middle of the take-over (its replica paused)" $mid
    $bad = 0
    foreach ($i in 1..3) { if (-not (DbComplete "t" $K.id)) { $bad++ }; Start-Sleep -Seconds 5 }
    Out { docker kill -s KILL $Nodes.f.c } | Out-Null
    foreach ($i in 1..6) { if (-not (DbComplete "t" $K.id)) { $bad++ }; Start-Sleep -Seconds 5 }
    Out { docker start $Nodes.f.c } | Out-Null
    Out { docker unpause $rep[0] } | Out-Null
    foreach ($i in 1..24) { if (-not (DbComplete "t" $K.id)) { $bad++ }; Start-Sleep -Seconds 5 }
    Assert "t's files/db is complete all the time" ($bad -eq 0) "$bad samples without it"
    $st = WaitStatus $K @("running", "error")
    Assert "the take-over goes on and the project runs on f" ($st.status -eq "running") "$($st.status): $($st.message)"
    AssertRows "every confirmed row is there" $K
    Assert "t's files/db is complete at the end" (DbComplete "t" $K.id)
    Assert "w is back as a follower" (Rejoin "w" $true)
    ClusterCli "t" @("replica", "on", $K.id) | Out-Null
    Assert "w is the writer again" (SwitchHome)
    return $true
}

function Step23 {
    if (-not (Calm "a release without replicas runs on a follower for a while")) { return $false }
    $K = $S.K
    $r = Req "GET" "$(View $K)/bulk?mb=200" @() "lb" 600
    Assert "the database is given 200 MB, so that a new copy takes a while" ($r.code -eq 200) "got $(Got $r)"
    AddRows $K 3 | Out-Null
    Out { docker rm -f $Nodes.f.c } | Out-Null
    $since = Stamp
    Assert "f runs the released node" (StartNode "f" $ReleasedImage)
    Assert "it follows" (WaitUntil 180 { (Role "f") -eq "follower" } 2000)
    if (OldFormat "f" $since) {
        AddRows $K 5 | Out-Null
        Start-Sleep -Seconds 20
        Assert "it takes nothing over: no files/db appears" (-not (HasFile "f" "sites/$($K.id)/files/db"))
    } else {
        Assert "it copies files/db" (WaitUntil 900 { DbComplete "f" $K.id } 5000)
        AddRows $K 5 | Out-Null
        Assert "what it copies is up to date" (WaitEqual @("sites/$($K.id)/files/db/appdb") 600 @("w", "f")) $script:lastDiff
    }
    $had = @(Confirmed)
    Out { docker rm -f $Nodes.f.c } | Out-Null
    $since = Stamp
    Assert "f runs the current image again" (StartNode "f" $Image)
    Assert "it follows" (WaitUntil 180 { (Role "f") -eq "follower" } 500)
    Out { docker kill -s KILL $Nodes.w.c } | Out-Null
    Assert "w is killed before the new copy is done" ((Clones "f" $K.id $since) -eq 0) "set-up: the copy was quicker"
    Aside "w" $false
    HaOut "w" $true
    Start-Sleep -Seconds 61
    $r = ClusterCli "f" @("promote", "--accept-loss", "--confirm", "w")
    Assert "f is promoted" (WaitUntil 180 { (Role "f") -eq "writer" } 2000) $r.out
    $st = WaitStatus $K @("running", "error") 600
    $miss = @(); if ($st.status -eq "running") { $miss = MissingRows $K $had }
    Measure-Note "promotion before the new copy was done" "$($st.status): $($st.message)"
    Assert "the project does not start on an older or empty database" ($st.status -ne "running" -or $miss.Count -eq 0) "status $($st.status), missing $($miss.Count) of $($had.Count) rows"
    Assert "w is back as a follower" (Rejoin "w" $true)
    return (FreshApp)
}

function Step24 {
    if (-not (Calm "a release without replicas in the middle of a take-over")) { return $false }
    $K = $S.K
    $M = NewContainerSite $OtherCompose $false
    Assert "a second container site runs" ($null -ne $M -and (WaitUntil 600 { ProjectOn $M.id $S.ids.w } 5000))
    if (-not $M) { return $false }
    AddRows $K 5 | Out-Null
    Assert "f replicates" (WaitReplicating $K.id @("f") 600)
    Start-Sleep -Seconds 5
    $rep = @(ReplicaContainers $K.id $S.ids.f)
    Assert "f has its replica" ($rep.Count -eq 1) ($rep -join ",")
    Out { docker pause $rep[0] } | Out-Null
    $since = Stamp
    $p = Emergency "w" "f" $true
    Assert "f is promoted" $p.ok $p.out
    $mid = WaitUntil 180 { (LogHas "f" "is being taken over from its replica" $since) -or (LogHas "f" "is stopped while its database is taken over" $since) } 1000
    Assert "f is in the middle of the take-over" $mid
    Out { docker rm -f $Nodes.f.c } | Out-Null
    Assert "f starts with the released node" (StartNode "f" $ReleasedImage)
    if (-not (WaitUntil 180 { (Role "f") -eq "writer" } 2000)) { ClusterCli "f" @("resume", "--yes") | Out-Null }
    Assert "it writes" (WaitUntil 180 { (Role "f") -eq "writer" } 2000) "role $(Role 'f')"
    $script:msg = ""
    $said = WaitUntil 600 { $script:msg = (ContainerState $K "f").message; $script:msg.Contains('"db" is not a folder') } 5000
    Assert "the released node says that db is not a folder" $said $script:msg
    Assert "the other site's project runs there" (WaitUntil 600 { ProjectOn $M.id $S.ids.f } 5000) (((Projects $M.id).Values) -join ",")
    Out { docker rm -f $Nodes.f.c } | Out-Null
    Assert "f is back on the current image" (StartNode "f" $Image)
    Out { docker unpause $rep[0] } | Out-Null
    Assert "it writes" (WaitUntil 180 { (Role "f") -eq "writer" } 2000) "role $(Role 'f')"
    $st = WaitStatus $K @("running")
    Assert "the take-over goes on and the project runs" ($st.status -eq "running") "$($st.status): $($st.message)"
    AssertRows "every confirmed row is there" $K
    Assert "w is back as a follower" (Rejoin "w" $true)
    Api $M "DELETE" "" | Out-Null
    Assert "w is the writer again" (SwitchHome)
    return $true
}

# Use-Copy starts the database from a kept copy on the writer n and asserts
# that the rows of $there come back and those of $gone, written since, do not.
function Use-Copy([string]$n, $site, [string]$name, [string[]]$there, [string[]]$gone) {
    $o = Dx $Nodes[$n].c "echo yes | sitebin cluster replica use $($site.id) $name"
    Say "replica use: $($o -replace "`n", ' / ')"
    $script:rows = $null
    $ok = WaitUntil 600 {
        $script:rows = SiteRows $site
        if ($null -eq $script:rows) { return $false }
        return (@($gone | Where-Object { $script:rows -contains $_ }).Count -eq 0 -and @($there | Where-Object { $script:rows -notcontains $_ }).Count -eq 0)
    } 5000
    Assert "replica use starts the database from the kept copy" $ok "want $($there.Count) rows, without $($gone.Count): $o"
}

# LastAside: the newest folder of changes that node n has set aside, complete.
function LastAside([string]$n) { return (Dx $Nodes[$n].c "ls -d /data/cluster/diverged/*/set-aside.json 2>/dev/null | sort -V | tail -1 | xargs -r dirname") }
# AsideRows: the rows in the database of the site in such a folder. A server
# runs on a copy of it, as docs/cluster-databases.md says.
function AsideRows([string]$n, [string]$aside, [string]$siteId) {
    $c = $Nodes[$n].c
    $dir = "$aside/units/sites/$siteId/files/db"
    Out { docker exec -u 0 $c sh -c "rm -rf /data/look && cp -a $dir /data/look" } | Out-Null
    $u = Dx $c "stat -c %u:%g /data/look"
    $img = Out { docker images -q mysql }
    Out { docker rm -f sbc-look } | Out-Null
    Out { docker run -d --name sbc-look --network none --user $u --tmpfs "/var/run/mysqld:mode=1777" --mount "type=volume,src=sbc-host,dst=/var/lib/mysql,volume-subpath=$n/look" $img.Split("`n")[0].Trim() mysqld --skip-replica-start --event-scheduler=OFF } | Out-Null
    $script:aside = @()
    WaitUntil 120 {
        $o = Out { docker exec sbc-look mysql -uroot -prootpassword -N -e "SELECT n FROM appdb.e2e_rows" }
        $script:aside = @($o -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ -match '^\d+$' })
        return ($script:aside.Count -gt 0)
    } 2000 | Out-Null
    Out { docker rm -f sbc-look } | Out-Null
    Out { docker exec -u 0 $c rm -rf /data/look } | Out-Null
    return $script:aside
}

# KeptOf: the copies of the site's database that are out of use on node n. One
# that only the database's record names yet has no day (record_only): it is put
# out of use once its successor replicates.
function KeptOf([string]$n, [string]$siteId) {
    $sx = Status $n
    if (-not $sx) { return @() }
    return @($sx.copies | Where-Object { $_.site -eq $siteId -and -not $_.record_only })
}

function Step25 {
    if (-not (Calm "a released node cannot take over")) { return $false }
    $K = $S.K
    AddRows $K 5 | Out-Null
    Assert "f replicates" (WaitReplicating $K.id @("f") 600)
    Start-Sleep -Seconds 5
    $before = @(Confirmed)
    # On a kept cluster f may have copies of an earlier run of this step.
    $script:known = @(KeptOf "f" $K.id | ForEach-Object { $_.name })
    Out { docker rm -f $Nodes.f.c } | Out-Null
    Assert "f starts with the released node's image" (StartNode "f" $ReleasedImage)
    Assert "it follows" (WaitUntil 180 { (Role "f") -eq "follower" } 2000)
    # As docs/cluster-databases.md asks before a downgrade. With its container
    # there the replica is asked once f is back, and one of which the writer has
    # everything is deleted after an hour instead of being kept for 30 days.
    $old = @((Out { docker ps -aq --filter label=io.sitebin.replica=true --filter "label=io.sitebin.node=$($S.ids.f)" --filter "label=io.sitebin.site=$($K.id)" }) -split "`n" | Where-Object { $_ })
    Measure-Note "the released node leaves the containers of f's replica" "$($old.Count)"
    foreach ($c in $old) { Out { docker rm -f $c } | Out-Null }
    Out { docker network disconnect sbc-cluster $Nodes.w.c } | Out-Null
    HaOut "w" $true
    Start-Sleep -Seconds 61
    $r = ClusterCli "f" @("promote", "--accept-loss", "--confirm", "w")
    Assert "its promotion is refused for its version" ($r.code -ne 0 -and $r.out.Contains("older than the writer's")) $r.out
    Out { docker network connect --ip $Nodes.w.clu --alias cluster-w sbc-cluster $Nodes.w.c } | Out-Null
    HaOut "w" $false
    Out { docker rm -f $Nodes.f.c } | Out-Null
    Assert "f is back on the current image" (StartNode "f" $Image)
    Assert "it follows" (WaitUntil 180 { (Role "f") -eq "follower" } 2000)
    $script:kept = @()
    WaitUntil 900 { $script:kept = @(KeptOf "f" $K.id | Where-Object { $script:known -notcontains $_.name }); $script:kept.Count -ge 1 } 5000 | Out-Null
    $kept = @($script:kept)
    $day = ""; $name = ""
    if ($kept.Count -ge 1) { $day = "$($kept[0].deleted_on)"; $name = "$($kept[0].folder)/$($kept[0].name)" }
    $days = 0.0; if ($day) { $days = ([DateTime]::Parse($day).ToUniversalTime() - (Get-Date).ToUniversalTime()).TotalDays }
    Assert "the former replica is in status, to be deleted 30 days from now" ($days -gt 29 -and $days -lt 31) "copies $($kept.Count), deleted_on '$day'"
    Out { docker restart $Nodes.f.c } | Out-Null
    WaitUntil 180 { (Role "f") -eq "follower" } 2000 | Out-Null
    $again = @(KeptOf "f" $K.id | Where-Object { "$($_.folder)/$($_.name)" -eq $name })
    Assert "that day is the same after a restart" ($again.Count -eq 1 -and "$($again[0].deleted_on)" -eq $day) "before '$day'"
    Assert "f replicates anew" (WaitReplicating $K.id @("f") 900) (DbState $K.id "f")
    AddRows $K 3 | Out-Null
    $later = @(Confirmed | Where-Object { $before -notcontains $_ })
    WaitUntil 600 { Promotable "w" "f" } 5000 | Out-Null
    $out = SwitchTo "w" "f"
    Assert "f becomes the writer" (WaitUntil 300 { (Role "f") -eq "writer" } 2000) $out
    Assert "the project runs on f" (WaitUntil 600 { ProjectOn $K.id $S.ids.f } 5000)
    Use-Copy "f" $K $name $before $later
    $S.rows = ($before -join ",")
    Assert "w is the writer again" (SwitchHome)
    return $true
}

function Step26 {
    if (-not (Calm "a follower with containers off")) { return $false }
    $K = $S.K
    AddRows $K 3 | Out-Null
    $r = Req "GET" "$(View $K)/bulk?mb=300" @() "lb" 600
    Assert "the database is given 300 MB, so that its files take a while" ($r.code -eq 200) "got $(Got $r)"
    Out { docker rm -f $Nodes.t.c } | Out-Null
    Assert "t starts with containers off" (StartNode "t" $Image @("SITEBIN_CONTAINERS=off"))
    Assert "it follows" (WaitUntil 180 { (Role "t") -eq "follower" } 500)
    $out = SwitchTo "w" "t" 60
    Assert "a switch is first refused with the site's name" ($out.Contains($K.id) -and (Role "w") -eq "writer") $out
    $files = WaitUntil 900 { (DbComplete "t" $K.id) -and -not (ClusterCli "w" @("status")).out.Contains("not complete yet") } 5000
    Assert "t gets the database's files, and nothing is missing any more" $files (ClusterCli "w" @("status")).out
    $out = SwitchTo "w" "t" 30
    Assert "it is no target all the same: as the writer it would run no project" ($out.Contains("configuration differs from the writer's: containers") -and (Role "w") -eq "writer") $out
    Out { docker rm -f $Nodes.t.c } | Out-Null
    Assert "t starts with containers on again" (StartNode "t" $Image)
    Assert "it replicates again" (WaitReplicating $K.id @("t") 900) (DbState $K.id "t")
    WaitUntil 600 { Promotable "w" "t" } 5000 | Out-Null
    $out = SwitchTo "w" "t"
    Assert "then the switch is taken" (WaitUntil 300 { (Role "t") -eq "writer" } 2000) $out
    $st = WaitStatus $K @("running")
    Assert "the project runs on t" ($st.status -eq "running") "$($st.status): $($st.message)"
    AssertRows "every confirmed row is there" $K
    Req "GET" "$(View $K)/bulk/drop" @() "lb" 120 | Out-Null
    Assert "w is the writer again" (SwitchHome)
    return $true
}

function Step27 {
    if (-not (Calm "deleting the container site")) { return $false }
    $K = $S.K
    Assert "f and t have replica containers" (@(ReplicaContainers $K.id $S.ids.f).Count -eq 1 -and @(ReplicaContainers $K.id $S.ids.t).Count -eq 1)
    $r = Api $K "DELETE" ""
    Assert "the site is deleted" ($r.code -in 200, 204) "got $(Got $r): $($r.body)"
    Assert "its replica containers are gone on both followers" (WaitUntil 300 { @(ReplicaContainers $K.id).Count -eq 0 } 3000) ((ReplicaContainers $K.id) -join ",")
    Assert "their networks are gone" (WaitUntil 120 { @(ReplicaNetworks $K.id).Count -eq 0 } 3000) ((ReplicaNetworks $K.id) -join ",")
    foreach ($n in "f", "t") {
        Assert "the folders of the site and of its replicas are gone on $n" (WaitUntil 300 { -not (HasFile $n "cluster/node/replicas/$($K.id)") -and -not (HasFile $n "sites/$($K.id)/files") } 3000)
    }
    $S.K = $null
    return (FreshApp)
}

function Step28 {
    if (-not (Calm "changes received and not applied at a promotion")) { return $false }
    $K = $S.K
    AddRows $K 3 | Out-Null
    $rep = @(ReplicaContainers $K.id $S.ids.f)
    Assert "f has its replica" ($rep.Count -eq 1) ($rep -join ",")
    # f's Sitebin starts a stopped thread again at its next look, so this may
    # take more than one try.
    foreach ($try in 1..6) {
        Out { docker exec $rep[0] mysql -uroot -prootpassword -e "STOP REPLICA SQL_THREAD" } | Out-Null
        AddRows $K 5 | Out-Null
        Start-Sleep -Seconds 1
        $rs = Out { docker exec $rep[0] mysql -uroot -prootpassword -e "SHOW REPLICA STATUS\G" }
        if ($rs -match "Replica_SQL_Running: No") { break }
    }
    Assert "f has received the last rows and not applied them" ($rs -match "Replica_SQL_Running: No") "set-up: $($rs -replace "`n", ' / ')"
    $p = Emergency "w" "f"
    Assert "f is promoted" $p.ok $p.out
    $st = WaitStatus $K @("running", "error")
    Assert "the project runs on f" ($st.status -eq "running") "$($st.status): $($st.message)"
    AssertRows "what f had received is applied: every confirmed row is there" $K
    $shared = @(Confirmed)
    $n = (NextBlock) + 1
    $r = Req "GET" "$(View $K)/rows/add?n=$n" @() "w" 30
    Assert "cut off, w takes a row alone" ($r.code -eq 200) "got $(Got $r)"
    $was = LastAside "w"
    Assert "w is back as a follower" (Rejoin "w")
    WaitUntil 120 { (LastAside "w") -ne $was } 2000 | Out-Null
    $held = @(AsideRows "w" (LastAside "w") $K.id)
    $miss = @((@($shared) + @("$n")) | Where-Object { $held -notcontains $_ })
    Assert "w has set its database aside, with that row and every one before it" ($held.Count -gt 0 -and $miss.Count -eq 0) "held $($held.Count), missing $($miss -join ',')"
    AddRows $K 3 | Out-Null
    Assert "w is the writer again" (SwitchHome)
    AssertRows "every confirmed row is there" $K
    return $true
}

# ReplicaRows: the rows that the replica of the site's database on a node has.
function ReplicaRows([string]$n, [string]$siteId) {
    $rep = @(ReplicaContainers $siteId $S.ids[$n])
    if ($rep.Count -ne 1) { return @() }
    $o = Out { docker exec $rep[0] mysql -uroot -prootpassword -N -e "SELECT n FROM appdb.e2e_rows" }
    return @($o -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ -match '^\d+$' })
}

# Holdings: what a follower holds of everything: its sites, its replica
# containers, the folders of its replicas and its kept copies.
function Holdings([string]$n) {
    $sites = Dx $Nodes[$n].c "ls /data/sites | sort"
    $folders = Dx $Nodes[$n].c "cd /data/cluster/node/replicas 2>/dev/null && find . -mindepth 2 -maxdepth 3 -type d | sort"
    $ids = Out { docker ps -aq --no-trunc --filter label=io.sitebin.replica=true --filter "label=io.sitebin.node=$($S.ids[$n])" }
    $copies = @((Status $n).copies | ForEach-Object { "$($_.site)/$($_.folder)/$($_.name)" } | Sort-Object)
    return "sites[$sites] folders[$folders] containers[$(($ids -split "`n" | Sort-Object) -join ' ')] copies[$($copies -join ' ')]"
}

function Step29 {
    if (-not (Calm "a writer whose sites are missing")) { return $false }
    $K = $S.K
    # A kept copy on t: while w is cut off, f, the writer, takes a row that
    # only t receives. Then f is away, and w is promoted without that row. On a
    # kept cluster t may have copies of an earlier run of this step.
    $script:known = @(KeptOf "t" $K.id | ForEach-Object { $_.name })
    AddRows $K 3 | Out-Null
    WaitUntil 600 { Promotable "w" "f" } 5000 | Out-Null
    SwitchTo "w" "f" | Out-Null
    Assert "f is the writer" (WaitUntil 300 { (Role "f") -eq "writer" -and (Role "w") -eq "follower" } 2000)
    Assert "the project runs on f and w replicates" ((WaitUntil 600 { ProjectOn $K.id $S.ids.f } 5000) -and (WaitReplicating $K.id @("w") 900))
    $n = (NextBlock) + 1
    Out { docker network disconnect sbc-cluster $Nodes.w.c } | Out-Null
    $r = Req "GET" "$(View $K)/rows/add?n=$n" @() "f" 30
    $has = WaitUntil 60 { (ReplicaRows "t" $K.id) -contains "$n" } 2000
    Out { docker network disconnect sbc-cluster $Nodes.f.c } | Out-Null
    Out { docker network connect --ip $Nodes.w.clu --alias "cluster-w" sbc-cluster $Nodes.w.c } | Out-Null
    $of = @(ReplicaRows "w" $K.id)
    Assert "t has a row that w lacks" ($has -and $of.Count -gt 0 -and $of -notcontains "$n") "set-up: got $(Got $r), on t $has, w has $($of.Count) rows"
    $p = Emergency "f" "w"
    Assert "w is promoted" $p.ok $p.out
    Assert "f is back as a follower" (Rejoin "f")
    if (-not (Calm "a writer whose sites are missing, with a kept copy")) { return $false }
    Assert "t keeps its copy, which has what w lacks" (WaitUntil 600 { @(KeptOf "t" $K.id | Where-Object { $script:known -notcontains $_.name }).Count -ge 1 } 5000) (ClusterCli "t" @("status")).out
    AddRows $K 3 | Out-Null
    $since = Stamp
    Start-Sleep -Seconds 20
    $f0 = Holdings "f"; $t0h = Holdings "t"
    $dumps = "cd /data && find . -path '*db-restores*' -type f | sed 's#^./sites.away/#./sites/#' | sort"
    $d0 = Dx $Nodes.w.c $dumps
    $swap = 'cd $D && mv sites sites.away && mkdir sites && chown $(stat -c %u:%g sites.away) sites && chmod $(stat -c %a sites.away) sites'
    # Under the running writer first: it answers its followers with an error.
    Dx $Nodes.w.c ($swap.Replace('$D', '/data')) | Out-Null
    Start-Sleep -Seconds 90
    Assert "with sites/ empty under the running writer, f and t keep everything" ((Holdings "f") -eq $f0 -and (Holdings "t") -eq $t0h) "f $(Holdings 'f') was $f0"
    # A start: it is refused.
    $from = Stamp
    Out { docker restart $Nodes.w.c } | Out-Null
    $said = WaitUntil 120 { (LogHas "w" "the sites are missing, but nobody deleted them" $from) -and (LogHas "w" "does not start as the writer" $from) } 3000
    Assert "the writer does not start, and says why" $said (Logs "w" $from)
    Start-Sleep -Seconds 180
    Assert "w serves nothing" ((Health "w") -ne 200) "serve $(Health 'w')"
    Assert "f and t keep every site, replica and copy" ((Holdings "f") -eq $f0 -and (Holdings "t") -eq $t0h) "f $(Holdings 'f') was $f0; t $(Holdings 't') was $t0h"
    Out { docker stop $Nodes.w.c } | Out-Null
    $b = Out { docker run --rm -v sbc-host:/host -e SITEBIN_DATA_DIR=/host/w --entrypoint sitebin $Image backup /tmp/x.tar.gz }
    Assert "a backup is refused meanwhile" ($LASTEXITCODE -ne 0 -and $b.Contains("sites are missing")) $b
    $o = Out { docker run --rm --user 0 -v sbc-host:/host --entrypoint sh $Image -c "cd /host/w && rmdir sites && mv sites.away sites && echo back" }
    Assert "the folder is put back" ($o -eq "back") $o
    Out { docker start $Nodes.w.c } | Out-Null
    Assert "w writes again" (WaitUntil 180 { (Role "w") -eq "writer" -and (Role "f") -eq "follower" -and (Role "t") -eq "follower" } 2000)
    Assert "the project runs" (WaitUntil 600 { ProjectOn $K.id $S.ids.w } 5000)
    AssertRows "every confirmed row is there" $K
    Assert "f and t replicate" (WaitReplicating $K.id @("f", "t") 900)
    Assert "without a new copy" ((Clones "f" $K.id $since) -eq 0 -and (Clones "t" $K.id $since) -eq 0)
    Assert "no database is noted as missing and no dump is gone" (@((Status "w").held).Where({ $_ }).Count -eq 0 -and (Dx $Nodes.w.c $dumps) -eq $d0) (ClusterCli "w" @("status")).out
    return $true
}

# JoinNode starts x or y with an empty folder and a join token, on w's current
# one when none is given. It takes no containers.
function JoinNode([string]$n, [string]$img = $Image, [string]$tok = "") {
    Out { docker rm -f $Nodes[$n].c } | Out-Null
    Out { docker run --rm --user 0 -v sbc-host:/host --entrypoint sh $Image -c "rm -rf /host/$n && mkdir -p /host/$n && chown sitebin:sitebin /host/$n" } | Out-Null
    if (-not $tok) { $tok = Token }
    StartNode $n $img @("SITEBIN_CLUSTER_JOIN=cluster-w:7443", "SITEBIN_CLUSTER_JOIN_TOKEN=$tok", "SITEBIN_CONTAINERS=off") | Out-Null
}
function Token {
    if ((ClusterCli "w" @("token")).out -match "(sbj_[A-Za-z0-9_\-]+)") { return $Matches[1] }
    return ""
}
function Follows([string]$n) { return (WaitUntil 180 { (Role $n) -eq "follower" } 2000) }
function DbStartedAt($site) {
    $db = @((Projects $site.id).Keys | Where-Object { $_ -match '-db($|\.)' })
    if ($db.Count -ne 1) { return "" }
    return (Out { docker inspect -f "{{.State.StartedAt}}" $db[0] })
}
function EventState($site) { return "$((Req 'GET' "$(View $site)/event" @() 'lb' 30).body)".Trim() }

# Recreate puts node n on an image, on its own data.
function Recreate([string]$n, [string]$img) {
    Out { docker rm -f $Nodes[$n].c } | Out-Null
    return (StartNode $n $img)
}

function Step30 {
    if (-not (Calm "back to the released version and up again")) { return $false }
    $K = $S.K
    AddRows $K 5 | Out-Null
    # Down, as the documentation says: the writer first.
    Assert "no site is held back" (@((Status "w").held).Where({ $_ }).Count -eq 0)
    Assert "w runs the released node's image" (Recreate "w" $ReleasedImage)
    if (-not (WaitUntil 180 { (Role "w") -eq "writer" } 2000)) { ClusterCli "w" @("resume", "--yes") | Out-Null }
    Assert "it writes" (WaitUntil 180 { (Role "w") -eq "writer" } 2000) "role $(Role 'w')"
    AssertRows "the released writer has every row" $K
    foreach ($n in "f", "t") {
        Assert "$n runs the released node's image" (Recreate $n $ReleasedImage)
        $own = @((Out { docker ps -aq --filter label=io.sitebin.replica=true --filter "label=io.sitebin.node=$($S.ids[$n])" }) -split "`n" | Where-Object { $_ })
        if ($own.Count) { Out { docker rm -f $own } | Out-Null }
        Out { docker network prune -f --filter label=io.sitebin.replica=true --filter "label=io.sitebin.node=$($S.ids[$n])" } | Out-Null
        Assert "$n copies the database as files" (WaitUntil 900 { DbComplete $n $K.id } 5000)
    }
    AddRows $K 5 | Out-Null
    AssertRows "every confirmed row is there on the released version" $K
    # Up: the followers first, the writer last.
    foreach ($n in "f", "t") {
        Assert "$n is upgraded" (Recreate $n $Image)
        Assert "it follows the released writer" (WaitUntil 180 { (Role $n) -eq "follower" } 2000)
    }
    Assert "w is upgraded" (Recreate "w" $Image)
    if (-not (WaitUntil 180 { (Role "w") -eq "writer" } 2000)) { ClusterCli "w" @("resume", "--yes") | Out-Null }
    Assert "it writes" (WaitUntil 180 { (Role "w") -eq "writer" } 2000) "role $(Role 'w')"
    $st = WaitStatus $K @("running")
    Assert "the project runs" ($st.status -eq "running") "$($st.status): $($st.message)"
    # A database gets the replication settings at its project's next start.
    Api $K "POST" "/containers/restart" | Out-Null
    Assert "f and t replicate again" (WaitReplicating $K.id @("f", "t") 900) "f=$(DbState $K.id 'f') t=$(DbState $K.id 't')"
    AssertRows "every confirmed row is there" $K
    return $true
}

function Step31 {
    if (-not (Calm "removing a node changes the instance secret and the CA")) { return $false }
    $K = $S.K
    # While a member runs a version that knows nothing of a new CA, the CA stays.
    # Once that member is updated, the writer replaces it by itself.
    $sec = SecretSum "w"; $ca = CaSum "w"
    JoinNode "x" $ReleasedImage
    Assert "a fourth node joins with the released version" (Follows "x")
    JoinNode "y"
    Assert "and a fifth with this one" (Follows "y")
    $tok = Token
    $r = ClusterCli "w" @("remove", "y", "--keep-secret")
    Assert "y is removed, every node has confirmed it" ($r.code -eq 0 -and $r.out.StartsWith("removed y") -and -not $r.out.Contains("have not confirmed")) $r.out
    Assert "the output says that the CA stays because of x" ($r.out.Contains("CA key was NOT replaced: these nodes run an earlier version of Sitebin, which cannot go on with a new CA key: x;")) $r.out
    Assert "nobody lists y any more" (-not (Lists "w" "y") -and -not (Lists "f" "y") -and -not (Lists "t" "y") -and -not (Lists "x" "y"))
    Start-Sleep -Seconds 20
    Assert "the CA and the secret are as before" ((CaSum "w") -eq $ca -and (CaSum "f") -eq $ca -and (CaSum "x") -eq $ca -and (SecretSum "w") -eq $sec)
    Out { docker rm -f $Nodes.y.c $Nodes.x.c } | Out-Null
    StartNode "x" $Image @("SITEBIN_CONTAINERS=off") | Out-Null
    Assert "x is updated" (Follows "x")
    $new = WaitUntil 120 { $n = CaSum "w"; $n -and $n -ne $ca -and (CaSum "f") -eq $n -and (CaSum "t") -eq $n -and (CaSum "x") -eq $n } 2000
    Assert "then every node has a new CA" $new "old $ca w $(CaSum 'w') f $(CaSum 'f') t $(CaSum 't') x $(CaSum 'x')"
    Assert "the secret stays (--keep-secret)" ((SecretSum "w") -eq $sec)
    $since = Stamp
    JoinNode "y" $Image $tok
    Start-Sleep -Seconds 30
    Assert "a token from before the new CA lets nobody join" ((Role "y") -ne "follower" -and -not (Lists "w" "y")) (Logs "y" $since)
    Out { docker rm -f $Nodes.y.c } | Out-Null
    JoinNode "y" $ReleasedImage
    Start-Sleep -Seconds 30
    Assert "nor does the released version, and its log says why" (-not (Lists "w" "y") -and (Logs "y").Contains("cannot join it; install the version the writer runs")) (Logs "y")
    Out { docker rm -f $Nodes.y.c } | Out-Null
    $r = Upload $S.A "after-the-new-ca.txt" "synced"
    Assert "the nodes go on syncing" ($r.code -eq 200 -and (WaitEqual @("sites/$($S.A.id)") 60)) $script:lastDiff

    # A member that is away has not confirmed the removal: no new secret then,
    # and the member has the new list and the new CA once it is back.
    JoinNode "y"
    Assert "a node joins with a new token" (Follows "y")
    $ca = CaSum "w"
    Out { docker stop $Nodes.x.c } | Out-Null
    $r = ClusterCli "w" @("remove", "y")
    Assert "the removal names x, which is away" ($r.code -eq 0 -and $r.out.Contains("have not confirmed that y is removed: x.")) $r.out
    Assert "and keeps the secret" ($r.out.Contains("The instance secret was NOT replaced") -and (SecretSum "w") -eq $sec) $r.out
    Out { docker rm -f $Nodes.y.c } | Out-Null
    Out { docker start $Nodes.x.c } | Out-Null
    Assert "x takes the new list and the new CA when it is back" (WaitUntil 180 { $n = CaSum "w"; $n -ne $ca -and (CaSum "x") -eq $n -and (CaSum "f") -eq $n -and -not (Lists "x" "y") } 2000) "old $ca w $(CaSum 'w') x $(CaSum 'x')"
    Assert "the database has an event switched on" ((EventState $K) -eq "event=ENABLED")
    if (-not (Calm "removing a node")) { return $false }
    $since = Stamp
    $old = SecretSum "w"; $at = DbStartedAt $K; $ca = CaSum "w"
    $r = ClusterCli "w" @("remove", "x")
    Assert "x is removed, and every node has confirmed it" ($r.code -eq 0 -and $r.out.StartsWith("removed x") -and -not $r.out.Contains("have not confirmed")) $r.out
    Assert "f and t do not list it when the command ends" (-not (Lists "f" "x") -and -not (Lists "t" "x"))
    Assert "the output names the new CA key and the new instance secret" ($r.out.Contains("has a new CA key") -and $r.out.Contains("gets a new instance secret")) $r.out
    Assert "w, f and t hold a new secret" (WaitUntil 180 { $n = SecretSum "w"; $n -ne "" -and $n -ne $old -and (SecretSum "f") -eq $n -and (SecretSum "t") -eq $n } 2000) "w $(SecretSum 'w') f $(SecretSum 'f') t $(SecretSum 't') old $old"
    Assert "and a new CA" (WaitUntil 60 { $n = CaSum "w"; $n -ne "" -and $n -ne $ca -and (CaSum "f") -eq $n -and (CaSum "t") -eq $n } 2000) "w $(CaSum 'w') f $(CaSum 'f') t $(CaSum 't') old $ca"
    Assert "x still has the old ones" ((SecretSum "x") -in @($old, "") -and (CaSum "x") -in @($ca, "")) "$(SecretSum 'x') $(CaSum 'x')"
    Assert "w and f serve again, t follows" (WaitUntil 180 { (Health "w") -eq 200 -and (Health "f") -eq 200 -and (HaState "f") -eq "UP" -and (Role "t") -eq "follower" } 2000) "w $(Health 'w') f $(Health 'f') $(HaState 'f') t $(Role 't')"
    Assert "the project is started once more" (WaitUntil 600 { $now = DbStartedAt $K; $now -and $now -ne $at } 5000)
    $again = DbStartedAt $K
    Start-Sleep -Seconds 300
    Assert "and only once" ((DbStartedAt $K) -eq $again) "started $again, then $(DbStartedAt $K)"
    Assert "f and t replicate again" (WaitReplicating $K.id @("f", "t") 900)
    Assert "without a new copy" ((Clones "f" $K.id $since) -eq 0 -and (Clones "t" $K.id $since) -eq 0)
    AddRows $K 5 | Out-Null
    AssertRows "every confirmed row is there" $K

    # The same, with the writer killed right after it.
    JoinNode "x"
    Assert "a fourth node joins again" (Follows "x")
    if (-not (Calm "removing a node, then losing the writer")) { return $false }
    AddRows $K 5 | Out-Null
    Start-Sleep -Seconds 5
    $since = Stamp
    $old = SecretSum "f"
    ClusterCli "w" @("remove", "x") | Out-Null
    Assert "f gets the new secret" (WaitUntil 180 { $n = SecretSum "f"; $n -and $n -ne $old } 200)
    # The command ends only once f and t have confirmed the removal. Promoted
    # without it, f would list x again.
    Assert "and does not list x" (-not (Lists "f" "x"))
    $p = Emergency "w" "f" $true
    Assert "f is promoted" $p.ok $p.out
    $st = WaitStatus $K @("running", "error") 180
    Assert "the take-over is through within 3 minutes" ($st.status -eq "running") "$($st.status): $($st.message)"
    Measure-Note "take-over after a new secret" "password of before: $(LogHas 'f' "still has the password of the instance's secret before" $since)"
    AssertRows "every confirmed row is there" $K
    Assert "the event is still switched on" ((EventState $K) -eq "event=ENABLED") (EventState $K)
    $named = @($Three | Where-Object { (Logs $_).Contains("Sb1-") })
    Assert "no node's log holds a database password" ($named.Count -eq 0) ($named -join ",")
    # The database's own folder is left out: MySQL keeps the replication login
    # in a table of its own, and old pages of it stay in the undo files.
    $o = Dx $Nodes.f.c "mkdir /tmp/b && sitebin backup /tmp/b.tar.gz >/dev/null 2>&1 && tar -xzf /tmp/b.tar.gz -C /tmp/b && echo files `$(find /tmp/b -type f | wc -l) && grep -rl Sb1- /tmp/b | grep -v /files/db/; rm -rf /tmp/b /tmp/b.tar.gz"
    Assert "nor does a backup of f outside the database's own files" ($o -match '^files [1-9][0-9]*$') $o
    $left = "ls /data/cluster/node/replicas/*/*/account/replaced 2>/dev/null"
    Assert "no replaced password is left on f" (WaitUntil 300 { -not (Dx $Nodes.f.c $left) } 5000)
    Assert "w is back as a follower" (Rejoin "w" $true)
    Assert "t replicates, without a replaced password" ((WaitReplicating $K.id @("t") 900) -and (WaitUntil 300 { -not (Dx $Nodes.t.c $left) } 5000))
    Out { docker rm -f $Nodes.x.c } | Out-Null
    Assert "w is the writer again" (SwitchHome)
    return $true
}

function Step32 {
    if (-not (Calm "leaving the cluster")) { return $false }
    $K = $S.K
    # A node that was removed: leave takes its replicas away, and needs
    # --delete-copies because nobody answers for them any more.
    $old = SecretSum "w"
    $r = ClusterCli "w" @("remove", "f")
    Assert "f is removed" ($r.code -eq 0) $r.out
    Assert "w and t start again with a new secret" (WaitUntil 180 { $n = SecretSum "w"; $n -ne "" -and $n -ne $old -and (SecretSum "t") -eq $n } 2000)
    Assert "t replicates again" (WaitReplicating $K.id @("t") 900) (DbState $K.id "t")
    Start-Sleep -Seconds 20
    # Removed, f does not start any more.
    $r = ClusterCliOnce "f" @("leave")
    Assert "leave on the removed node wants --delete-copies" ($r.code -ne 0 -and $r.out.Contains("delete-copies")) $r.out
    $r = ClusterCliOnce "f" @("leave", "--delete-copies")
    Assert "with it, the node leaves" ($r.code -eq 0) $r.out
    Assert "its replicas are gone" (WaitUntil 120 { @(ReplicaContainers $K.id $S.ids.f).Count -eq 0 } 3000)

    # A follower that leaves does not take the database along.
    # It refuses while it keeps copies out of use (step 29 leaves one on t).
    $r = ClusterCli "t" @("leave")
    if ($r.code -ne 0 -and $r.out.Contains("/kept-") -and -not $r.out.Contains("a complete copy")) {
        $r = ClusterCli "t" @("leave", "--delete-copies")
    }
    Assert "t leaves and names the database that is not in its folder" ($r.code -eq 0 -and $r.out.Contains("$($K.id)/db")) $r.out
    Assert "its replicas are gone" (WaitUntil 120 { @(ReplicaContainers $K.id $S.ids.t).Count -eq 0 } 3000)

    # The folder on its own. The nodes share one engine, so w and its
    # projects go first: a single instance would take their names.
    Out { docker stop $Nodes.w.c } | Out-Null
    $own = @((Out { docker ps -aq --filter label=io.sitebin.managed=true }) -split "`n" | Where-Object { $_ })
    if ($own.Count) { Out { docker rm -f $own } | Out-Null }
    Out { docker rm -f $Nodes.t.c } | Out-Null
    Out { docker run --rm --user 0 -v sbc-host:/host --entrypoint rm $Image -f /host/t/cluster/left } | Out-Null
    Assert "t starts as a single instance" (StartNode "t" $Image)
    Assert "it answers" (WaitUntil 180 { (Api $K "GET" "" "" @() "t").code -eq 200 } 3000) (Logs "t")
    Start-Sleep -Seconds 90
    $st = ContainerState $K "t"
    Measure-Note "the folder on its own" "$($st.status): $($st.message)"
    Assert "the project does not start on an empty database" ($st.status -ne "running") "$($st.status): $($st.message)"
    $d = "/data/sites/$($K.id)/files/db"
    Assert "the place of the database is kept by an empty file" ((Dx $Nodes.t.c "[ -f $d ] && [ ! -s $d ] && echo yes || echo no") -eq "yes")

    # Its instance restore keeps what it knows about that database, and a new
    # cluster holds the project until a person decides.
    Out { docker run --rm --user 0 -v sbc-backups:/backups --entrypoint sh $Image -c "mkdir -p /backups/t && chown sitebin:sitebin /backups/t" } | Out-Null
    $agentT = @("run", "-d", "--name", "sbc-agent-t", "--network", "none", "--user", "0", "-v", "sbc-host:/host", "-v", "sbc-sock-t:/run/sitebin-agent",
        "-v", "sbc-backups:/backups", "-v", "${workD}:/cfg:ro", "-v", "/var/run/docker.sock:/var/run/docker.sock", "--entrypoint", "/usr/bin/sitebin", $Image,
        "agent", "-data", "/host/t", "-source", "dir", "-dir", "/backups/t", "-backup-now", "sh /cfg/backup-now-t.sh", "-container", $Nodes.t.c, "-state", "/host/agent-state-t")
    Out { docker @agentT } | Out-Null
    Assert "an agent runs beside t" (WaitUntil 30 { (Out { docker logs sbc-agent-t }).Contains("sitebin agent up") })
    $b = Out { docker exec sbc-agent-t sh /cfg/backup-now-t.sh }
    Assert "t is backed up" ($LASTEXITCODE -eq 0) $b
    Assert "the operator signs in again" (SignIn $Admin "admin" "t")
    $script:snap = ""
    WaitUntil 150 {
        $x = Req "GET" "https://$base/account/api/admin/backups" @("-b", (Jar "admin")) "t"
        if ($x.body -match '"(hourly-\d{8}T\d{6})"') { $script:snap = $Matches[1]; return $true }
        return $false
    } 5000 | Out-Null
    $csrf = Csrf "admin" "t"
    $r = Req "POST" "https://$base/account/admin/backups/restore" @("-b", (Jar "admin"), "-H", "X-Sitebin-UI: json", "--data-urlencode", "csrf=$csrf", "--data-urlencode", "snapshot=$($script:snap)", "--data-urlencode", "confirm=restore") "t"
    Assert "t's instance restore is accepted" ($r.code -eq 202) "got $(Got $r): $($r.body)"
    $script:rs = ""
    WaitUntil 400 {
        $x = Req "GET" "https://$base/account/api/admin/backups" @("-b", (Jar "admin")) "t" 20
        try { $script:rs = ($x.body | ConvertFrom-Json).status.restore.state } catch { $script:rs = "" }
        return ($script:rs -in "done", "failed", "rolled-back")
    } 5000 | Out-Null
    Assert "the restore is done" ($script:rs -eq "done") "state $($script:rs)"
    $note = "/data/cluster/not-here/$($K.id)/db"
    Assert "the restored folder still knows which database it does not have" (HasFile "t" "cluster/not-here/$($K.id)/db")
    Assert "and is no cluster node" (-not (HasFile "t" "cluster/cluster.json"))
    Start-Sleep -Seconds 90
    Assert "the project is still held" ((ContainerState $K "t").status -ne "running" -and (Dx $Nodes.t.c "[ -f $d ] && [ ! -s $d ] && echo yes || echo no") -eq "yes")
    $r = ClusterCli "t" @("init", "--name", "t", "--address", "cluster-t:7443")
    Assert "t founds a cluster" ($r.code -eq 0) $r.out
    Out { docker restart $Nodes.t.c } | Out-Null
    Assert "it writes" (WaitUntil 180 { (Role "t") -eq "writer" } 2000) "role $(Role 't')"
    Start-Sleep -Seconds 60
    $held = @((Status "t").held | Where-Object { $_.site -eq $K.id })
    Assert "the project is held, and status names the database with no-copy" ((ContainerState $K "t").status -ne "running" -and $held.Count -eq 1 -and $held[0].reason -eq "no-copy") (ClusterCli "t" @("status")).out
    $r = ClusterCli "t" @("replica", "forget", $K.id)
    Assert "replica forget does nothing without a yes" ($r.code -ne 0 -and $r.out.Contains("nothing changed")) $r.out
    $o = Out { docker exec $Nodes.t.c sh -c "echo yes | sitebin cluster replica forget $($K.id)" }
    Assert "with it, the site may start" ($LASTEXITCODE -eq 0) $o
    $st = WaitStatus $K @("running") 900 "t"
    Assert "the project starts with an empty database" ($st.status -eq "running") "$($st.status): $($st.message)"
    Assert "and the note is gone" (-not (HasFile "t" "cluster/not-here/$($K.id)"))
    Out { docker rm -f sbc-agent-t } | Out-Null
    Assert "no container with io.sitebin.replica is left" (-not (Out { docker ps -aq --filter label=io.sitebin.replica=true })) (Out { docker ps -a --filter label=io.sitebin.replica=true --format "{{.Names}}" })
    return $true
}

# ------------------------------------------------------------------ main ----

$t0 = Get-Date
if ($Build) {
    Write-Host "== building $Image (1.4.0) and $OldImage (1.1.0)" -ForegroundColor Cyan
    docker build --build-arg EDITION=enterprise --build-arg VERSION=1.4.0 -t $Image $repo
    if ($LASTEXITCODE -ne 0) { Write-Host "build of $Image failed" -ForegroundColor Red; exit 1 }
    docker build --build-arg EDITION=enterprise --build-arg VERSION=1.1.0 -t $OldImage $repo
    if ($LASTEXITCODE -ne 0) { Write-Host "build of $OldImage failed" -ForegroundColor Red; exit 1 }
    $script:stepRows["build"] = "{0:F0} s" -f ((Get-Date) - $t0).TotalSeconds
}
foreach ($img in $Image, $OldImage) {
    Out { docker image inspect $img } | Out-Null
    if ($LASTEXITCODE -ne 0) { Write-Host "image $img is missing: run with -Build" -ForegroundColor Red; exit 1 }
}
$git = Get-Command git -ErrorAction SilentlyContinue
if (-not $git) { Write-Host "git is required on the host" -ForegroundColor Red; exit 1 }

WriteScripts

# The cluster runs on a Docker engine of its own: one Docker-in-Docker
# container, sbc-dind, on this host's engine. Its container projects get
# networks from that engine's own address pools, and nothing a node does to
# containers, networks or volumes reaches another project on this host.
$inner = "tcp://127.0.0.1:$DindPort"
if ($From -gt 1) {
    if (-not (Test-Path $stateFile)) { Write-Host "no kept run to continue ($stateFile)" -ForegroundColor Red; exit 1 }
    LoadState
    $lost = $From -gt 16 -and $S.K -and (Api $S.K "GET" "").code -eq 404
    $env:DOCKER_HOST = $inner
} else {
    RemoveEngine
    # The request bodies and loop logs of an earlier run.
    Get-ChildItem $work -File | Where-Object { $_.Name -match '^(j\d+\.json|f\d+-.+|.+\.log|.+\.stop|.+\.end|.+\.part)$' } | Remove-Item -ErrorAction SilentlyContinue
    $ports = @($HttpPort, $HttpsPort, $MailPort, $DindPort)
    foreach ($n in $Three) { $ports += @($Nodes[$n].http, $Nodes[$n].https, $Nodes[$n].health) }
    $busy = @($ports | Where-Object { Get-NetTCPConnection -State Listen -LocalPort $_ -ErrorAction SilentlyContinue })
    if ($busy.Count) { Write-Host "ports in use on this host: $($busy -join ', ')" -ForegroundColor Red; exit 1 }
    $pub = @()
    foreach ($p in $ports) { if ($p -ne $DindPort) { $pub += @("-p", "127.0.0.1:${p}:$p") } }
    Write-Host "== an engine of its own, networks, volumes, Pebble, HAProxy, Mailpit and the helper" -ForegroundColor Cyan
    $o = HostDocker (@("run", "-d", "--name", "sbc-dind", "--privileged", "-e", "DOCKER_TLS_CERTDIR=",
            "-p", "127.0.0.1:${DindPort}:2375") + $pub + @("-v", "${workHost}:/e2e/work", "-v", "${cfgSrcHost}:/e2e/cluster:ro", $Dind))
    $env:DOCKER_HOST = $inner
    $up = WaitUntil 120 { Out { docker version --format "{{.Server.Version}}" } | Out-Null; $LASTEXITCODE -eq 0 } 1000
    Assert "the cluster's own Docker engine runs" $up $o
    if (-not $up) { Write-Host (HostDocker @("logs", "sbc-dind")); RemoveEngine; exit 1 }
    # The nodes reach the engine's socket through its group.
    $S.sockGid = HostDocker @("exec", "sbc-dind", "stat", "-c", "%g", "/var/run/docker.sock")
    if ($S.sockGid -notmatch '^\d+$') { Write-Host "the engine's socket has no group: $($S.sockGid)" -ForegroundColor Red; RemoveEngine; exit 1 }
    $tar = Join-Path $work "images.tar"
    $o = HostDocker @("save", "-o", $tar, $Image, $OldImage)
    $o2 = Out { docker load -i $tar }
    Remove-Item $tar -ErrorAction SilentlyContinue
    $o3 = ""
    foreach ($img in $Pebble, $Challtestsrv, $HAProxy, $Curl, $Mailpit, $ReleasedImage) { $o3 += Out { docker pull -q $img } }
    $have = @($Image, $OldImage, $ReleasedImage, $Pebble, $Challtestsrv, $HAProxy, $Curl, $Mailpit | Where-Object { Out { docker image inspect $_ } | Out-Null; $LASTEXITCODE -eq 0 })
    Assert "the engine holds the three Sitebin images and the pinned ones" ($have.Count -eq 8) "$o $o2 $o3"
    if ($have.Count -ne 8) { RemoveEngine; exit 1 }

    # Configuration the nodes share.
    Copy-Item (Join-Path $cfgSrc "pebble-config.json") (Join-Path $work "pebble-config.json") -Force
    $tiers = '[{"id":"pro","label":"Pro","max_site_bytes":1073741824,"max_files":20000,"max_sites":200,"max_account_bytes":21474836480,"webdav":true,"git":true,"analytics":true,"custom_domains":20,"max_expiry_days":0,"max_containers":6,"trusted":false,"admin":true}]'
    [IO.File]::WriteAllText((Join-Path $cfg "tiers.json"), $tiers)
    $envLines = @(
        "SITEBIN_BASE_DOMAIN=$base",
        "SITEBIN_TLS_SNIPPET=issuer internal",
        "SITEBIN_ACME_CA=https://pebble:14000/dir",
        "SITEBIN_ACME_CA_ROOT=/cfg/pebble.minica.pem",
        "SITEBIN_ACME_EMAIL=ops@example.test",
        "SITEBIN_ACCOUNT_MODE=tiers",
        "SITEBIN_TIERS_FILE=/cfg/tiers.json",
        "SITEBIN_DEFAULT_TIER=pro",
        "SITEBIN_ADMIN_ACCOUNTS=$Admin",
        "SITEBIN_DOMAIN_VERIFICATION=off",
        "SITEBIN_CONTAINERS=docker",
        "SITEBIN_ANALYTICS=on",
        "SITEBIN_TRACK_VIEWS=true",
        "SITEBIN_FORMS_SMTP_HOST=mailpit",
        "SITEBIN_FORMS_SMTP_PORT=1025",
        "SITEBIN_FORMS_SMTP_FROM=forms@example.test",
        "SITEBIN_ABUSE_ALERTS_TO=ops@example.test",
        "SITEBIN_RATE_AUTH_PER_5MIN=2000",
        "SITEBIN_RATE_CREATE_PER_HOUR=2000",
        "SITEBIN_RATE_CREATE_BURST=2000",
        "SITEBIN_PROXY_FROM=$PublicNet.10",
        "SITEBIN_CLUSTER_HEALTH_LISTEN=:7444",
        "SITEBIN_CLUSTER_STALE_AFTER=1m",
        "SITEBIN_CLUSTER_TEST_HOLD=1",
        "SITEBIN_SNAPSHOTS_AGENT=/run/sitebin-agent/agent.sock"
    )
    [IO.File]::WriteAllText($envFile, (($envLines -join "`n") + "`n"))

    Out { docker network create --subnet "$PublicNet.0/24" sbc-public } | Out-Null
    Out { docker network create --subnet "$ClusterNet.0/24" sbc-cluster } | Out-Null
    foreach ($v in $Volumes) { Out { docker volume create $v } | Out-Null }
    Out { docker run --rm --user 0 -v sbc-host:/host --entrypoint sh $Image -c "mkdir -p /host/w /host/f /host/t /host/x /host/y && chown sitebin:sitebin /host/w /host/f /host/t /host/x /host/y" } | Out-Null
    Out { docker run -d --name sbc-challtestsrv --network sbc-public --ip "$PublicNet.11" $Challtestsrv "-defaultIPv4=$PublicNet.10" "-defaultIPv6=" "-dnsserver=:8053" "-http01=" "-https01=" "-tlsalpn01=" "-doh=" "-management=:8055" } | Out-Null
    Out { docker run -d --name sbc-pebble --network sbc-public --ip "$PublicNet.12" --network-alias pebble -e PEBBLE_VA_SLEEPTIME=3 -e PEBBLE_WFE_NONCEREJECT=0 -v "${workD}/pebble-config.json:/cfg/pebble-config.json:ro" $Pebble -config /cfg/pebble-config.json -dnsserver "$PublicNet.11:8053" } | Out-Null
    Out { docker run -d --name sbc-mailpit --network sbc-public --ip "$PublicNet.13" --network-alias mailpit -p "${MailPort}:8025" $Mailpit } | Out-Null
    Out { docker run -d --name sbc-helper --network sbc-public --ip "$PublicNet.50" -v "${workD}:/work" --entrypoint sleep $Curl 1000000 } | Out-Null
    Out { docker run -d --name sbc-haproxy --network sbc-public --ip "$PublicNet.10" -p "${HttpPort}:80" -p "${HttpsPort}:443" -v "${cfgSrcD}/haproxy.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro" -v "${workD}:/work" $HAProxy } | Out-Null
    # Pebble's image has no shell: copy the root its ACME server's
    # certificate chains to (the nodes trust it for the directory).
    WaitUntil 30 { Out { docker cp "sbc-pebble:/test/certs/pebble.minica.pem" (Join-Path $cfg "pebble.minica.pem") } | Out-Null; $LASTEXITCODE -eq 0 } | Out-Null
    $infraUp = @("sbc-challtestsrv", "sbc-pebble", "sbc-mailpit", "sbc-helper", "sbc-haproxy" | Where-Object { -not (Running $_) })
    Assert "Pebble, challtestsrv, Mailpit, HAProxy and the helper run" ($infraUp.Count -eq 0 -and (Test-Path (Join-Path $cfg "pebble.minica.pem"))) ($infraUp -join ",")
    if ($infraUp.Count) { foreach ($c in $infraUp) { Write-Host (Out { docker logs $c }) }; RemoveEngine; exit 1 }
}

$titles = @("",
    "init and join", "syncing", "a held file is never served", "statistics", "certificates",
    "rotation and refusals", "forwarding", "a container site", "the planned switchover",
    "kill -9 during each switchover step", "kill -9 during an apply", "the staleness limit",
    "emergency promotion and the returning writer", "the returning writer that reaches nobody",
    "the version rule", "an instance restore", "planned restarts",
    "a paused replica", "a restarted follower and a killed database", "a compose file that does not parse, then a switchover",
    "the database out of the compose file at a promotion", "one node with files, two with replicas",
    "a released node on a follower for a while", "a released node in the middle of a take-over",
    "a released node cannot take over", "a follower with containers off",
    "deleting a container site", "changes received and not applied, and what the old writer took alone",
    "a writer whose sites are missing", "back to the released version and up again",
    "removing a node changes the instance secret and the CA", "leave, remove, restore and init")
$stopped = $false
# A step that was cut short may have left a node of the kept cluster on another
# image or setting, or stopped, or cost it its container site; and step 31
# ended the sessions.
if ($From -ge 16) {
    foreach ($n in $Three) {
        $is = "$(Out { docker inspect -f '{{.Config.Image}} {{.Config.Env}}' $Nodes[$n].c })"
        if ($is.StartsWith("$Image ") -and -not $is.Contains("SITEBIN_CONTAINERS=off")) { Out { docker start $Nodes[$n].c } | Out-Null; continue }
        Say "$n is started anew on $Image"
        Out { docker rm -f $Nodes[$n].c } | Out-Null
        StartNode $n $Image | Out-Null
    }
    WaitUntil 180 { (WriterNode) -ne "" -and (SignIn $Admin "admin") } 3000 | Out-Null
    # Step 32 removes f: an f that left joins again with an empty folder.
    if ((Out { docker run --rm --user 0 -v sbc-host:/host --entrypoint sh $Image -c "[ -e /host/f/cluster/left ] && echo left" }) -match "left") {
        Say "f joins again"
        Out { docker rm -f $Nodes.f.c } | Out-Null
        Out { docker run --rm --user 0 -v sbc-host:/host --entrypoint sh $Image -c "mv /host/f /host/f-left-$(Get-Random) && mkdir /host/f && chown sitebin:sitebin /host/f" } | Out-Null
        $t = ClusterCli "w" @("token")
        if ($t.out -match "(sbj_[A-Za-z0-9_\-]+)") {
            StartNode "f" $Image @("SITEBIN_CLUSTER_JOIN=cluster-w:7443", "SITEBIN_CLUSTER_JOIN_TOKEN=$($Matches[1])") | Out-Null
            WaitUntil 180 { (Role "f") -eq "follower" } 2000 | Out-Null; ClusterCli "w" @("serve", "on", "f") | Out-Null
            $S.ids.f = NodeId "f"; SaveState
        }
    }
}
if ($lost) { Say "the container site is gone: a new one"; FreshApp | Out-Null }
foreach ($n in 1..32) {
    if ($n -lt $From -or $n -gt $Until) { continue }
    Write-Host "== step $n of 33: $($titles[$n])" -ForegroundColor Cyan
    $ts = Get-Date
    $p0 = $script:pass; $f0 = $script:fail
    $ok = & "Step$n" | Select-Object -Last 1
    $script:stepRows["step $n"] = "{0}: passed {1}, failed {2}, {3:F0} s" -f $titles[$n], ($script:pass - $p0), ($script:fail - $f0), ((Get-Date) - $ts).TotalSeconds
    SaveState
    if ($ok -ne $true) { Write-Host "step $n could not go on" -ForegroundColor Red; $stopped = $true; break }
}

if ($Keep) {
    Write-Host "kept running: https://${base}:$HttpsPort/ through HAProxy ($Admin / $Password)"
    Write-Host "continue with -From $([Math]::Min($Until + 1, 33)); remove everything with -From 33"
} else {
    Write-Host "== step 33 of 33: cleanup" -ForegroundColor Cyan
    # Everything the script made, the nodes' containers, networks and volumes
    # included, is inside sbc-dind.
    RemoveEngine
    Assert "nothing of the script is left on this host's engine" (-not (HostDocker @("ps", "-aq", "--filter", "name=^/sbc-dind$")))
    Remove-Item $stateFile -ErrorAction SilentlyContinue
}

Write-Host ""
Write-Host "== measured" -ForegroundColor Cyan
foreach ($k in $script:measured.Keys) { Write-Host "  ${k}: $($script:measured[$k])" }
Write-Host "  the writer's digest walks: not counted here; no log line or status field shows them (the in-process tests count them)"
Write-Host ""
Write-Host "== steps" -ForegroundColor Cyan
foreach ($k in $script:stepRows.Keys) { Write-Host "  ${k}: $($script:stepRows[$k])" }
$wall = (Get-Date) - $t0
Write-Host ("  wall time: {0:F0} min {1:F0} s" -f [Math]::Floor($wall.TotalMinutes), $wall.Seconds)
Write-Host ""
Write-Host "passed $($script:pass), failed $($script:fail)" -ForegroundColor $(if ($script:fail) { "Red" } else { "Green" })
if ($script:fail -or $stopped) { exit 1 }
