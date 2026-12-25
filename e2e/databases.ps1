# Sitebin Enterprise -- database backups E2E: a container project with MySQL
# and PostgreSQL, a `sitebin agent` beside the instance, and the host's real
# Docker Engine.
#
#   powershell -File e2e\databases.ps1 [-Image sitebin:dev-ee] [-Bind] [-Fill 1000] [-Keep]
#
# Both databases move money between accounts, without a pause, while a backup
# runs: every transaction writes one line and two balances. A copy is
# consistent when the balances add up to what was there at the start, and each
# is what the lines say. Verifies: the backup holds a consistent copy of both
# databases, a restore of the site rebuilds them from it, a restore can be
# undone the same way, a database that cannot be asked is named with the
# reason, and the instance restore rebuilds them too. The same for a backup
# another tool makes of the data folder, between `sitebin databases dump` and
# `clear`: a dump left over from an earlier one is called outdated, and one
# the server refuses, an empty one and one that lost its end leave the project
# on the copied files, which it says. A backup that is killed while its dumps
# wait for a lock leaves no process behind in the databases' containers.
# Every rebuilt server is a new one (MySQL's server UUID, PostgreSQL's system
# identifier), so a silent fall back to the copied files fails.
#
# Measures on the way what a request to each database takes before and during
# a dump, and how large the dumps are; -Fill adds that many thousand rows of
# ballast to each. -Bind keeps the data in a folder of the Engine's host
# instead of a volume. Pulls the two images; takes about twenty minutes.
#
# Refuses to run beside another Sitebin with containers on the same Engine:
# the instance restore removes every container a Sitebin manages.
param(
    [string]$Image = "sitebin:dev-ee",
    [int]$Port = 8112,
    [int]$Fill = 0,
    [switch]$Bind,
    [switch]$Keep
)

$ErrorActionPreference = "Continue"
$base = "sitebin.localtest.me"
$origin = "http://${base}:$Port"
$name = "sitebin-db-e2e"
$agent = "sitebin-db-agent"
$hostVol = "sitebin-db-host"
$sockVol = "sitebin-db-sock"
$bkVol = "sitebin-db-backups"
$bindDir = "/var/lib/sitebin-db-e2e"
$work = Join-Path $PSScriptRoot ".work"
New-Item -ItemType Directory -Force $work | Out-Null
$workDocker = ($work -replace '\\', '/')
$rootPw = "e2e-root-word"
$site = $null

$script:pass = 0; $script:fail = 0
function Assert([string]$n, [bool]$c, [string]$d = "") {
    if ($c) { $script:pass++; Write-Host "  ok   $n" -ForegroundColor Green }
    else { $script:fail++; Write-Host "  FAIL $n  $d" -ForegroundColor Red }
}
function Req([string]$method, [string]$url, [string[]]$extra = @(), [int]$max = 120) {
    $bodyFile = Join-Path $work "db-b.tmp"
    Remove-Item $bodyFile -ErrorAction SilentlyContinue
    $code = & curl.exe @(@("-s", "-X", $method, "-o", $bodyFile, "-w", "%{http_code}", "--max-time", "$max") + $extra + @($url))
    $body = ""; if (Test-Path $bodyFile) { $body = [IO.File]::ReadAllText($bodyFile) }
    return @{ code = [int]$code; body = $body }
}
function Cleanup {
    docker rm -f $name $agent 2>$null | Out-Null
    if ($site) {
        $ids = docker ps -aq --filter "label=io.sitebin.site=$($site.id)"
        if ($ids) { docker rm -f $ids 2>$null | Out-Null }
        $nets = docker network ls -q --filter "label=io.sitebin.site=$($site.id)"
        if ($nets) { docker network rm $nets 2>$null | Out-Null }
    }
    if ($Bind) { docker run --rm --user 0 -v "/var/lib:/l" --entrypoint rm $Image -rf "/l/sitebin-db-e2e" 2>$null | Out-Null }
    docker volume rm $hostVol $sockVol $bkVol 2>$null | Out-Null
}
function Finish {
    Write-Host ""
    Write-Host "passed $($script:pass), failed $($script:fail)" -ForegroundColor $(if ($script:fail) { "Red" } else { "Green" })
    if ($Keep) { Write-Host "kept running: $origin (db@example.com / password12345), agent $agent" } else { Cleanup }
    if ($script:fail) { exit 1 } else { exit 0 }
}

# ---- the databases, asked over TCP: the server the images run while they
# initialise answers on its socket only ----
function Sql([string]$service, [string]$sql) {
    $f = Join-Path $work "db-$service.sql"; $c = Join-Path $work "db-$service.cmd"
    [IO.File]::WriteAllText($f, $sql)
    if ($service -eq "db") { $client = 'MYSQL_PWD=$MYSQL_ROOT_PASSWORD exec mysql -h127.0.0.1 -uroot -N -B bank' }
    else { $client = 'exec psql -X -q -At -v ON_ERROR_STOP=1 -h 127.0.0.1 -U postgres -d bank' }
    [IO.File]::WriteAllText($c, "@docker exec -i sb-$($site.id)-$service sh -c `"$client`" < `"$f`" 2>&1`r`n")
    return ((& $c) | Out-String).Trim()
}
function WaitSql([string]$service, [int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds); $got = ""
    while ((Get-Date) -lt $deadline) {
        $got = Sql $service "SELECT 41+1;"
        if ($got -eq "42") { return $true }
        Start-Sleep -Seconds 3
    }
    Write-Host "   $service does not answer: $got"
    return $false
}
# State answers what a database holds, in the same fields for both.
$bad = "SELECT COUNT(*) FROM acct a LEFT JOIN (SELECT src, SUM(amt) s FROM moves GROUP BY src) o ON o.src = a.id LEFT JOIN (SELECT dst, SUM(amt) s FROM moves GROUP BY dst) i ON i.dst = a.id WHERE a.bal <> 1000 - COALESCE(o.s, 0) + COALESCE(i.s, 0)"
$state = @{
    db = "SELECT CONCAT_WS('|', (SELECT SUM(bal) FROM acct), ($bad), (SELECT COUNT(*) FROM moves), (SELECT HEX(t) FROM note), (SELECT COUNT(*) FROM mysql.user WHERE user = 'extra'), (SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = 'bank'), (SELECT COUNT(*) FROM information_schema.events WHERE event_schema = 'bank'), @@server_uuid);"
    pg = "SELECT CONCAT_WS('|', (SELECT SUM(bal) FROM acct), ($bad), (SELECT COUNT(*) FROM moves), (SELECT upper(encode(convert_to(t, 'UTF8'), 'hex')) FROM note), (SELECT COUNT(*) FROM pg_roles WHERE rolname = 'extra'), (SELECT COUNT(*) FROM pg_proc WHERE proname = 'churn'), 1, (SELECT system_identifier FROM pg_control_system()));"
}
function State([string]$service) {
    $raw = Sql $service $state[$service]
    $p = $raw.Split("|")
    if ($p.Count -ne 8) { return @{ raw = $raw; moves = -1; whole = $false; id = "" } }
    $whole = ($p[0] -eq "1000000" -and $p[1] -eq "0" -and $p[3] -eq "F09F8D95C3A4" -and $p[4] -eq "1" -and $p[5] -eq "1" -and $p[6] -eq "1")
    return @{ raw = $raw; moves = [long]$p[2]; whole = $whole; id = $p[7] }
}
# Probe asks each database one small write after the other, ten milliseconds
# apart, and notes how long each took. Times reads them back for a span of
# time, by the clock both servers share.
function Probe {
    docker exec -d "sb-$($site.id)-db" sh -c "MYSQL_PWD=`$MYSQL_ROOT_PASSWORD exec mysql -h127.0.0.1 -uroot probe --execute='CALL run()'" | Out-Null
    docker exec -d "sb-$($site.id)-pg" sh -c "exec psql -X -h 127.0.0.1 -U postgres -d bank -c 'CALL probe.run()'" | Out-Null
}
function Clock { return [double](Sql "pg" "SELECT extract(epoch FROM clock_timestamp());") }
# Span answers from when to when a command ran that printed /proc/uptime first
# and last, by the same clock.
function Span([string]$out) {
    $boot = [double](Sql "pg" "SELECT extract(epoch FROM clock_timestamp()) - split_part(pg_read_file('/proc/uptime'), ' ', 1)::float8;")
    $m = [regex]::Matches($out, "(?m)^(\d+\.\d+) \d+\.\d+\s*$")
    return @(($boot + [double]$m[0].Groups[1].Value), ($boot + [double]$m[$m.Count - 1].Groups[1].Value))
}
function Times([string]$what, [double]$from, [double]$to) {
    foreach ($service in "db", "pg") {
        $q = "SELECT CONCAT_WS('|', COUNT(*), MIN(CASE WHEN c >= 0.5 THEN us END), MIN(CASE WHEN c >= 0.95 THEN us END), MIN(CASE WHEN c >= 0.99 THEN us END), MAX(us)) FROM (SELECT us, CUME_DIST() OVER (ORDER BY us) c FROM probe.lat WHERE at BETWEEN $from AND $to) r;"
        $p = (Sql $service $q).Split("|")
        if ($p.Count -ne 5) { Write-Host "   $what, $service`: no times ($p)"; continue }
        $ms = $p[1..4] | ForEach-Object { "{0:N1}" -f ([double]$_ / 1000) }
        Write-Host ("   {0}, {1}: {2} writes in {3:N1} s; ms p50 {4}, p95 {5}, p99 {6}, max {7}" -f $what, $service, $p[0], ($to - $from), $ms[0], $ms[1], $ms[2], $ms[3])
    }
}
function Load {
    docker exec -d "sb-$($site.id)-db" sh -c "MYSQL_PWD=`$MYSQL_ROOT_PASSWORD exec mysql -h127.0.0.1 -uroot bank --execute='CALL churn()'" | Out-Null
    docker exec -d "sb-$($site.id)-pg" sh -c "exec psql -X -h 127.0.0.1 -U postgres -d bank -c 'CALL churn()'" | Out-Null
}

$mySeed = @'
CREATE TABLE acct (id INT PRIMARY KEY, bal INT NOT NULL);
INSERT INTO acct WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) SELECT i, 1000 FROM n;
CREATE TABLE moves (id BIGINT AUTO_INCREMENT PRIMARY KEY, src INT NOT NULL, dst INT NOT NULL, amt INT NOT NULL);
CREATE TABLE note (id INT PRIMARY KEY, t VARCHAR(50) CHARACTER SET utf8mb4) ENGINE=MyISAM;
INSERT INTO note VALUES (1, CONVERT(x'F09F8D95C3A4' USING utf8mb4));
CREATE USER 'extra'@'%' IDENTIFIED BY 'extra-word';
GRANT SELECT ON bank.* TO 'extra'@'%';
CREATE EVENT later ON SCHEDULE EVERY 1 YEAR DO DELETE FROM note WHERE id = 99;
DELIMITER //
CREATE PROCEDURE churn()
BEGIN
  DECLARE a, b, m INT;
  LOOP
    SET a = 1 + FLOOR(RAND() * 1000), b = 1 + FLOOR(RAND() * 1000), m = 1 + FLOOR(RAND() * 5);
    START TRANSACTION;
    INSERT INTO moves (src, dst, amt) VALUES (a, b, m);
    UPDATE acct SET bal = bal - m WHERE id = a;
    UPDATE acct SET bal = bal + m WHERE id = b;
    COMMIT;
  END LOOP;
END//
CREATE DATABASE probe//
CREATE TABLE probe.page (id INT PRIMARY KEY, n INT NOT NULL)//
INSERT INTO probe.page SELECT id, 0 FROM acct//
CREATE TABLE probe.lat (at DOUBLE NOT NULL, us INT NOT NULL)//
CREATE PROCEDURE probe.run()
BEGIN
  DECLARE t DOUBLE; DECLARE k INT;
  LOOP
    SET k = 1 + FLOOR(RAND() * 1000), t = UNIX_TIMESTAMP(SYSDATE(6));
    UPDATE probe.page SET n = n + 1 WHERE id = k;
    INSERT INTO probe.lat VALUES (t, (UNIX_TIMESTAMP(SYSDATE(6)) - t) * 1000000);
    DO SLEEP(0.01);
  END LOOP;
END//
CREATE TABLE probe.ballast (id INT PRIMARY KEY, a CHAR(64) NOT NULL, b CHAR(128) NOT NULL, KEY (a))//
CREATE PROCEDURE probe.fill(rowsk INT)
BEGIN
  DECLARE i INT DEFAULT 0;
  SET SESSION cte_max_recursion_depth = 1000;
  WHILE i < rowsk DO
    INSERT INTO probe.ballast WITH RECURSIVE n(j) AS (SELECT 1 UNION ALL SELECT j + 1 FROM n WHERE j < 1000) SELECT i * 1000 + j, SHA2(CONCAT(i, 'a', j), 256), SHA2(CONCAT(i, 'b', j), 512) FROM n;
    SET i = i + 1;
  END WHILE;
END//
DELIMITER ;
CALL probe.fill(FILLK);
SELECT 'seeded';
'@
$pgSeed = @'
CREATE TABLE acct (id INT PRIMARY KEY, bal INT NOT NULL);
INSERT INTO acct SELECT g, 1000 FROM generate_series(1, 1000) g;
CREATE TABLE moves (id BIGSERIAL PRIMARY KEY, src INT NOT NULL, dst INT NOT NULL, amt INT NOT NULL);
CREATE TABLE note (id INT PRIMARY KEY, t TEXT);
INSERT INTO note VALUES (1, convert_from('\xF09F8D95C3A4'::bytea, 'UTF8'));
CREATE ROLE extra LOGIN PASSWORD 'extra-word';
GRANT SELECT ON ALL TABLES IN SCHEMA public TO extra;
CREATE PROCEDURE churn() LANGUAGE plpgsql AS $$
DECLARE a INT; b INT; m INT;
BEGIN
  LOOP
    a := 1 + floor(random() * 1000); b := 1 + floor(random() * 1000); m := 1 + floor(random() * 5);
    INSERT INTO moves (src, dst, amt) VALUES (a, b, m);
    UPDATE acct SET bal = bal - m WHERE id = a;
    UPDATE acct SET bal = bal + m WHERE id = b;
    COMMIT;
  END LOOP;
END $$;
CREATE SCHEMA probe;
CREATE TABLE probe.page (id INT PRIMARY KEY, n INT NOT NULL);
INSERT INTO probe.page SELECT id, 0 FROM acct;
CREATE TABLE probe.lat (at DOUBLE PRECISION NOT NULL, us INT NOT NULL);
CREATE PROCEDURE probe.run() LANGUAGE plpgsql AS $$
DECLARE t DOUBLE PRECISION; k INT;
BEGIN
  LOOP
    k := 1 + floor(random() * 1000); t := extract(epoch FROM clock_timestamp());
    UPDATE probe.page SET n = n + 1 WHERE id = k;
    COMMIT;
    INSERT INTO probe.lat VALUES (t, (extract(epoch FROM clock_timestamp()) - t) * 1000000);
    COMMIT;
    PERFORM pg_sleep(0.01);
  END LOOP;
END $$;
CREATE TABLE probe.ballast (id INT PRIMARY KEY, a CHAR(64) NOT NULL, b CHAR(128) NOT NULL);
INSERT INTO probe.ballast SELECT g, encode(sha256(convert_to(g || 'a', 'UTF8')), 'hex'), encode(sha512(convert_to(g || 'b', 'UTF8')), 'hex') FROM generate_series(1, FILLK * 1000) g;
CREATE INDEX ON probe.ballast (a);
SELECT 'seeded';
'@
$mySeed = $mySeed.Replace("FILLK", "$Fill"); $pgSeed = $pgSeed.Replace("FILLK", "$Fill")

# backup-now: a `sitebin backup` of the data into the backups folder. It runs
# with the instance's own settings, which tell it where the Engine is.
$script = "#!/bin/sh`nset -e`nsleep 1`nf=/backups/hourly-`$(date -u +%Y%m%dT%H%M%S).tar.gz`ncat /proc/uptime`nSITEBIN_DATA_DIR=/host/data sitebin backup `"`$f.part`" 2>&1`ncat /proc/uptime`nmv `"`$f.part`" `"`$f`"`n"
[IO.File]::WriteAllText((Join-Path $work "db-backup-now.sh"), $script)
$tiers = '[{"id":"pro","label":"Pro","max_site_bytes":4294967296,"max_files":50000,"max_sites":10,"webdav":true,"custom_domains":5,"max_expiry_days":0,"max_containers":3,"trusted":true,"admin":true}]'
[IO.File]::WriteAllText((Join-Path $work "db-tiers.json"), $tiers)
$compose = @"
services:
  db:
    image: mysql-8.4
    environment:
      MYSQL_ROOT_PASSWORD: $rootPw
      MYSQL_DATABASE: bank
    volumes:
      - db:/var/lib/mysql
  pg:
    image: alpine-postgres-18
    environment:
      POSTGRES_PASSWORD: $rootPw
      POSTGRES_DB: bank
    volumes:
      - pg:/var/lib/postgresql
"@
$cf = Join-Path $work "db-compose.yaml"; [IO.File]::WriteAllText($cf, $compose)

Write-Host "== starting the agent and the enterprise image on $Port" -ForegroundColor Cyan
Cleanup
$others = (docker ps -a --filter "label=io.sitebin.managed" --format "{{.Names}}" | Out-String).Trim()
if ($others) { Write-Host "another Sitebin's containers are on this Engine, and this test would remove them: $others" -ForegroundColor Red; exit 2 }
if ($Bind) { $hostSrc = $bindDir; $dataMount = "type=bind,src=$bindDir/data,dst=/data" }
else { $hostSrc = $hostVol; $dataMount = "type=volume,src=$hostVol,dst=/data,volume-subpath=data" }
docker run --rm --user 0 -v "${hostSrc}:/host" --entrypoint sh $Image -c "mkdir -p /host/data && chown sitebin:sitebin /host/data" | Out-Null
$settings = @("-e", "SITEBIN_BASE_DOMAIN=${base}:$Port", "-e", "SITEBIN_HTTP_ONLY=true",
    "-e", "SITEBIN_ACCOUNT_MODE=tiers", "-e", "SITEBIN_TIERS_FILE=/cfg/db-tiers.json", "-e", "SITEBIN_DEFAULT_TIER=pro",
    "-e", "SITEBIN_DOMAIN_VERIFICATION=off", "-e", "SITEBIN_RATE_AUTH_PER_5MIN=500", "-e", "SITEBIN_ADMIN_ACCOUNTS=db@example.com",
    "-e", "SITEBIN_CONTAINERS=docker")
docker run -d --name $agent --user 0 -v "${hostSrc}:/host" -v "${sockVol}:/run/sitebin-agent" -v "${bkVol}:/backups" `
    -v "${workDocker}:/cfg:ro" -v "/var/run/docker.sock:/var/run/docker.sock" @settings --entrypoint /usr/bin/sitebin $Image `
    agent -data /host/data -source dir -dir /backups -backup-now "sh /cfg/db-backup-now.sh" -container $name -state /host/agent-state | Out-Null
if ($LASTEXITCODE -ne 0) { Write-Host "agent run failed" -ForegroundColor Red; Cleanup; exit 1 }
docker run -d --name $name -p "${Port}:80" --mount $dataMount `
    -v "${sockVol}:/run/sitebin-agent" -v "${workDocker}:/cfg:ro" `
    -v "/var/run/docker.sock:/var/run/docker.sock" --group-add 0 @settings `
    -e "SITEBIN_SNAPSHOTS_AGENT=/run/sitebin-agent/agent.sock" $Image | Out-Null
if ($LASTEXITCODE -ne 0) { Write-Host "docker run failed" -ForegroundColor Red; Cleanup; exit 1 }

$up = $false
for ($i = 0; $i -lt 40; $i++) { Start-Sleep -Milliseconds 700; if ((Req "GET" "$origin/").code -in 200, 303) { $up = $true; break } }
Assert "instance up" $up
if (-not $up) { docker logs $agent; docker logs $name; Finish }

$jar = Join-Path $work "db-cookies.txt"; Remove-Item $jar -ErrorAction SilentlyContinue
Req "POST" "$origin/account/signup" @("-c", $jar, "--data-urlencode", "email=db@example.com", "--data-urlencode", "password=password12345") | Out-Null
$r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "mode=container", "-F", "files=@$cf;filename=sitebin-container-compose.yaml")
Assert "container site created" ($r.code -eq 201) "got $($r.code): $($r.body)"
if ($r.code -ne 201) { docker logs $name; Finish }
$site = $r.body | ConvertFrom-Json
$edit = ($site.edit_url -split "/e/")[1]; $pw = $site.edit_password

function Api([string]$m, [string]$path, [int]$max = 120) { return Req $m "$origin/api/sites/$edit$path" @("-H", "X-Edit-Password: $pw") $max }
function WaitRunning([int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds); $c = $null
    while ((Get-Date) -lt $deadline) {
        $r = Api "GET" ""
        if ($r.code -eq 200) { $c = ($r.body | ConvertFrom-Json).container; if ($c.status -in "running", "error") { break } }
        Start-Sleep -Seconds 3
    }
    return $c
}
function Snap { return ((docker exec $agent sh /cfg/db-backup-now.sh) | Out-String) }
# WaitVersion answers the newest version once the agent has read every snapshot.
function WaitVersion([scriptblock]$cond, [int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds); $l = $null
    while ((Get-Date) -lt $deadline) {
        $r = Api "GET" "/backups"
        if ($r.code -eq 200) {
            $l = $r.body | ConvertFrom-Json
            if ($l.pending -eq 0) { foreach ($v in @($l.versions)) { if (& $cond $v) { return $v } } }
        }
        Start-Sleep -Seconds 5
    }
    Write-Host "   no such version: $($r.body)"
    return $null
}

Write-Host "   (pulling images and initialising both databases -- this takes a while)"
$c = WaitRunning 600
Assert "project running" ($c.status -eq "running") "$($c.status): $($c.message)"
$ready = (WaitSql "db" 240) -and (WaitSql "pg" 120)
Assert "both databases answer" $ready
if (-not $ready) { docker logs $name 2>&1 | Select-String "containers"; Finish }
$a = Sql "db" $mySeed; $b = Sql "pg" $pgSeed
Assert "both are filled" ($a -eq "seeded" -and $b -eq "seeded") "db: $a  pg: $b"
$my0 = State "db"; $pg0 = State "pg"
Assert "both start whole" ($my0.whole -and $pg0.whole) "$($my0.raw) / $($pg0.raw)"
# Every server seen so far: a rebuilt one is none of them.
$script:servers = @($my0.id, $pg0.id)

# ---- a backup another tool makes of the data folder, on the host ----
function DumpForHost {
    $out = (docker exec $name sh -c "cat /proc/uptime; sitebin databases dump 2>&1; cat /proc/uptime") | Out-String
    $out.Trim().Split("`n") | Where-Object { $_ -match "databases:" } | ForEach-Object { Write-Host "   $($_.Trim())" }
    return $out
}
function HostCopy([string]$id) {
    docker exec $agent sh -c "cd /host/data && tar -czf /backups/$id.part --exclude=./db-restore . ; mv /backups/$id.part /backups/$id.tar.gz" 2>&1 | Out-Null
}
function ClearDumps { return (docker exec $name sh -c "sitebin databases clear 2>&1" | Out-String).Trim() }
$left = "ls -d /host/data/db-dumps /host/data/tmp/db-* 2>/dev/null"

Probe
Start-Sleep -Seconds 20
$out = DumpForHost
$at = Span $out
Assert "databases dump dumps both" ($out.Contains("2 of 2 database(s) dumped")) $out
$sizes = (docker exec $agent sh -c "cd /host/data/db-dumps && find . -type f -exec ls -ln {} +") | Out-String
Write-Host $sizes.TrimEnd()
HostCopy "hourly-host"
$cleared = ClearDumps
Assert "databases clear leaves none" (-not $cleared -and -not ((docker exec $agent sh -c $left) | Out-String).Trim()) $cleared
Times "a small load, before the dump" ($at[0] - 19) $at[0]
Times "a small load, during the dump" $at[0] $at[1]
$h = WaitVersion { param($v) $v.snapshot -eq "hourly-host" } 180
Assert "that version holds a consistent copy of both" (@($h.databases).Count -eq 2 -and -not (@($h.databases) | Where-Object { $_.reason })) ($h | ConvertTo-Json -Compress -Depth 4)

# ---- a backup while both databases write ----
Load
$busy = $false
for ($i = 0; $i -lt 40; $i++) { Start-Sleep -Seconds 2; if ((State "db").moves -gt 200 -and (State "pg").moves -gt 200) { $busy = $true; break } }
Assert "both databases are writing" $busy
$t0 = Clock; $myA = State "db"; $pgA = State "pg"
Start-Sleep -Seconds 20
$t1 = Clock; $my1 = State "db"; $pg1 = State "pg"
$out = Snap
$t2 = Clock; $my2 = State "db"; $pg2 = State "pg"
Write-Host ("   transactions a second before the backup: db {0:N0}, pg {1:N0}; around it ({2:N1} s): db {3:N0}, pg {4:N0}" -f (($my1.moves - $myA.moves) / ($t1 - $t0)), (($pg1.moves - $pgA.moves) / ($t1 - $t0)), ($t2 - $t1), (($my2.moves - $my1.moves) / ($t2 - $t1)), (($pg2.moves - $pg1.moves) / ($t2 - $t1)))
$at = Span $out
$dumped = $at[0] + ([regex]::Matches($out, "in (\d+\.\d+) s") | ForEach-Object { [double]$_.Groups[1].Value } | Measure-Object -Maximum).Maximum
Times "a full load, before the backup" ($at[0] - 19) $at[0]
Times "a full load, during the dumps" $at[0] $dumped
Times "a full load, while the archive is written" $dumped $at[1]
$out.Trim().Split("`n") | Where-Object { $_ -match "databases:" } | ForEach-Object { Write-Host "   $($_.Trim())" }
Assert "they wrote while the backup ran" ($my2.moves -gt $my1.moves -and $pg2.moves -gt $pg1.moves) "db $($my1.moves) -> $($my2.moves), pg $($pg1.moves) -> $($pg2.moves)"
Assert "the backup dumped both" ($out.Contains("2 of 2 database(s) dumped")) $out
Assert "it leaves no dump in the data directory" (-not ((docker exec $agent sh -c "ls -d /host/data/db-dumps /host/data/tmp/db-* 2>/dev/null") | Out-String).Trim())
$v = WaitVersion { param($v) $v.snapshot -ne "hourly-host" -and @($v.databases).Count -eq 2 } 180
Assert "the version says it holds a consistent copy of both" ($v -and -not (@($v.databases) | Where-Object { $_.reason })) ($v | ConvertTo-Json -Compress -Depth 4)
if (-not $v) { Finish }

function CheckRestored([string]$what, [long]$myMin, [long]$myMax, [long]$pgMin, [long]$pgMax) {
    $c = WaitRunning 900
    Assert "$what`: the project runs again, without a remark" ($c.status -eq "running" -and -not $c.message) "$($c.status): $($c.message)"
    $ok = (WaitSql "db" 240) -and (WaitSql "pg" 120)
    $my = State "db"; $pg = State "pg"
    Assert "$what`: MySQL is whole: balances, lines, the MyISAM table, user, routine, event" ($ok -and $my.whole) $my.raw
    Assert "$what`: PostgreSQL is whole" ($ok -and $pg.whole) $pg.raw
    Assert "$what`: MySQL is as of the backup" ($my.moves -ge $myMin -and $my.moves -le $myMax) "$($my.moves), want $myMin to $myMax"
    Assert "$what`: PostgreSQL is as of the backup" ($pg.moves -ge $pgMin -and $pg.moves -le $pgMax) "$($pg.moves), want $pgMin to $pgMax"
    foreach ($s in @($my, $pg)) {
        Assert "$what`: the server is a new one, $($s.id)" ($s.id -and $s.id -notin $script:servers) "seen: $($script:servers -join ', ')"
        $script:servers += $s.id
    }
    $left = (docker ps -a --filter "label=io.sitebin.site=$($site.id)" --format "{{.Names}}" | Out-String)
    Assert "$what`: no import container is left" (-not $left.Contains("-restore")) $left
    return @{ my = $my; pg = $pg }
}

# ---- the owner restores it, with the load still running ----
$r = Api "POST" "/backups/$($v.snapshot)/restore" 900
Assert "the site restore answers 200 and names both databases" ($r.code -eq 200 -and @(($r.body | ConvertFrom-Json).restored.databases).Count -eq 2) "got $($r.code): $($r.body)"
if ($r.code -ne 200) { Finish }
$before = ($r.body | ConvertFrom-Json).restored.before
$one = CheckRestored "restored" $my1.moves $my2.moves $pg1.moves $pg2.moves

# ---- and undoes it: the snapshot the restore took first ----
$u = WaitVersion { param($v) $v.snapshot -eq $before } 180
$r = Api "POST" "/backups/$before/restore" 900
Assert "the snapshot taken first can be restored" ($u -and $r.code -eq 200) "got $($r.code): $($r.body)"
$two = CheckRestored "undone" $my2.moves ([long]::MaxValue) $pg2.moves ([long]::MaxValue)

# ---- the version the other tool made: from before the load ----
$r = Api "POST" "/backups/hourly-host/restore" 900
Assert "it can be restored" ($r.code -eq 200) "got $($r.code): $($r.body)"
$host1 = CheckRestored "restored from the host's copy" 0 0 0 0

# ---- a backup that is killed while its dumps wait for a table ----
function DumpTools([string]$service) { # those of a dump that run in its container
    $sh = 'for p in /proc/[0-9]*; do read -r c < $p/comm && case $c in mysqldump|pg_dump*) echo $c;; esac; done 2>/dev/null'
    return (docker exec "sb-$($site.id)-$service" sh -c $sh | Sort-Object | Out-String).Trim() -replace '\s+', ' '
}
docker exec -d "sb-$($site.id)-db" sh -c "MYSQL_PWD=`$MYSQL_ROOT_PASSWORD exec mysql -h127.0.0.1 -uroot bank --execute='LOCK TABLES acct WRITE; DO SLEEP(45)'" | Out-Null
docker exec -d "sb-$($site.id)-pg" sh -c "exec psql -X -h 127.0.0.1 -U postgres -d bank -c 'BEGIN' -c 'LOCK TABLE acct' -c 'SELECT pg_sleep(45)'" | Out-Null
Start-Sleep -Seconds 3
docker exec -d $name sitebin databases dump | Out-Null
$wait = ""
for ($i = 0; $i -lt 15; $i++) { Start-Sleep -Seconds 1; $wait = "$(DumpTools 'db') $(DumpTools 'pg')"; if ($wait -eq "mysqldump pg_dump pg_dumpall") { break } }
docker exec $name sh -c 'for p in /proc/[0-9]*; do case $(tr ''\0'' '' '' < $p/cmdline) in *sitebin\ databases\ dump*) kill -9 ${p#/proc/};; esac; done 2>/dev/null' | Out-Null
$killed = Get-Date; $rest = "?"
for ($i = 0; $i -lt 10; $i++) { $rest = "$(DumpTools 'db') $(DumpTools 'pg')".Trim(); if (-not $rest) { break }; Start-Sleep -Milliseconds 500 }
$held = Sql "pg" "SELECT count(*) FROM pg_locks WHERE relation = 'acct'::regclass AND mode = 'AccessExclusiveLock' AND granted;"
Write-Host ("   {0} s after the kill no dump runs" -f [int]((Get-Date) - $killed).TotalSeconds)
Assert "a killed backup leaves no dump behind in either container" ($wait -eq "mysqldump pg_dump pg_dumpall" -and -not $rest -and $held -eq "1") "before: $wait; after: $rest; the lock was held: $held"
$cleared = ClearDumps
Assert "and databases clear removes what it had begun" (-not $cleared -and -not ((docker exec $agent sh -c $left) | Out-String).Trim()) $cleared
Start-Sleep -Seconds 40

# ---- a dump the server refuses, and dumps left over from an earlier backup ----
# A site has three restores at once and one more every ten minutes.
function RestoreOnceAllowed([string]$snapshot) {
    for ($i = 0; $i -lt 24; $i++) {
        $r = Api "POST" "/backups/$snapshot/restore" 900
        if ($r.code -ne 429) { return $r }
        if ($i -eq 0) { Write-Host "   too many restores for now: waits for the next one" }
        Start-Sleep -Seconds 30
    }
    return $r
}
$out = DumpForHost
# Whole dumps, as if they were a day old.
function AgeDumps([int]$seconds) { docker exec $agent sh -c "cd /host/data/db-dumps && for f in run-*; do mv `$f run-`$((`${f#run-} - $seconds)); done" | Out-Null }
AgeDumps 86400
HostCopy "hourly-leftover"
AgeDumps -86400
docker exec $agent sh -c "echo 'THIS IS NO SQL;' >> /host/data/db-dumps/$($site.id)/db.mysql.sql" | Out-Null
HostCopy "hourly-broken"
# As after a power loss: nothing of one, and half of the other.
docker exec $agent sh -c "cd /host/data/db-dumps/$($site.id) && : > db.mysql.sql && head -c `$((`$(wc -c < pg.postgres.sql) / 2)) pg.postgres.sql > half && mv half pg.postgres.sql && ls -ln" | ForEach-Object { Write-Host "   $_" }
HostCopy "hourly-cut"
$cleared = ClearDumps
$o = WaitVersion { param($v) $v.snapshot -eq "hourly-leftover" } 180
Assert "dumps left over from an earlier backup are called outdated" (@($o.databases | Where-Object { $_.reason -eq "outdated" }).Count -eq 2) ($o | ConvertTo-Json -Compress -Depth 4)
$r = RestoreOnceAllowed "hourly-broken"
Assert "a version with a broken dump can be restored" ($r.code -eq 200) "got $($r.code): $($r.body)"
$c = WaitRunning 900
Assert "the project runs, and says which database is on the copied files" ($c.status -eq "running" -and $c.message.Contains("the database of db runs on the files the backup copied") -and -not $c.message.Contains("database of pg")) "$($c.status): $($c.message)"
$ok = (WaitSql "db" 240) -and (WaitSql "pg" 120)
$my = State "db"; $pg = State "pg"
Assert "MySQL is the server it was, and whole" ($ok -and $my.whole -and $my.id -eq $host1.my.id) "$($my.raw), want $($host1.my.id)"
Assert "PostgreSQL is a new one, and whole" ($pg.whole -and $pg.id -and $pg.id -notin $script:servers) $pg.raw
$script:servers += $pg.id

$k = WaitVersion { param($v) $v.snapshot -eq "hourly-cut" } 180
Assert "a version with an empty dump says so" (@($k.databases | Where-Object { $_.service -eq "db" -and $_.reason -eq "incomplete" }).Count -eq 1) ($k | ConvertTo-Json -Compress -Depth 4)
$r = RestoreOnceAllowed "hourly-cut"
Assert "it can be restored" ($r.code -eq 200) "got $($r.code): $($r.body)"
$c = WaitRunning 900
Assert "both databases run on the copied files, and the project says why" ($c.status -eq "running" -and $c.message.Contains("the database of db runs on the files the backup copied") -and $c.message.Contains("the database of pg runs on the files the backup copied") -and $c.message.Contains("not complete")) "$($c.status): $($c.message)"
$ok = (WaitSql "db" 240) -and (WaitSql "pg" 120)
$my = State "db"; $pg = State "pg"
Assert "MySQL holds all it held, and is the server it was" ($ok -and $my.whole -and $my.id -eq $host1.my.id) "$($my.raw), want $($host1.my.id)"
Assert "PostgreSQL does too" ($pg.whole -and $pg.id -eq $host1.pg.id) "$($pg.raw), want $($host1.pg.id)"

# ---- a database that cannot be asked ----
$x = Sql "db" "ALTER USER 'root'@'localhost' IDENTIFIED BY 'another-word'; SELECT 'changed';"
$out = Snap
Assert "a changed password costs that database its copy, not the backup" ($x -eq "changed" -and $out.Contains("access-denied") -and $out.Contains("1 of 2 database(s) dumped")) $out
$logs = $out + ((docker logs $agent 2>&1) | Out-String) + ((docker logs $name 2>&1) | Out-String)
Assert "no log holds a password" (-not $logs.Contains($rootPw) -and -not $logs.Contains("another-word") -and -not $logs.Contains("extra-word"))
$d = WaitVersion { param($v) @($v.databases | Where-Object { $_.reason -eq "access-denied" }).Count -eq 1 } 180
Assert "the version says which, and why" ($d -and @($d.databases | Where-Object { $_.service -eq "pg" -and -not $_.reason }).Count -eq 1) ($d | ConvertTo-Json -Compress -Depth 4)

# ---- the operator restores the whole instance to the first snapshot ----
$st = (Req "GET" "$origin/account/api/state" @("-b", $jar)).body | ConvertFrom-Json
$rows = @(((Req "GET" "$origin/account/api/admin/backups" @("-b", $jar)).body | ConvertFrom-Json).snapshots)
$row = $rows | Where-Object { $_.id -eq $v.snapshot }
$named = @(($rows | Where-Object { $_.id -eq $d.snapshot }).databases_without_copy)
Assert "the operator's list names the database without one, and why" ($named.Count -eq 1 -and $named[0].service -eq "db" -and $named[0].reason -eq "access-denied") ($named | ConvertTo-Json -Compress)
Assert "so does the agent's log" (((docker logs $agent 2>&1) | Out-String).Contains("$($site.id)/db: access-denied"))
Assert "the operator's list counts the consistent copies" ($row.databases_dumped -eq 2 -and $row.databases_files_only -eq 0) ($row | ConvertTo-Json -Compress)
$r = Req "POST" "$origin/account/admin/backups/restore" @("-b", $jar, "-H", "X-Sitebin-UI: json", "--data-urlencode", "csrf=$($st.account.csrf)", "--data-urlencode", "snapshot=$($v.snapshot)", "--data-urlencode", "confirm=restore")
Assert "the instance restore starts" ($r.code -eq 202) "got $($r.code): $($r.body)"
$s = @{ state = "timeout" }
for ($i = 0; $i -lt 90; $i++) {
    Start-Sleep -Seconds 4
    $q = Req "GET" "$origin/account/api/admin/backups" @("-b", $jar)
    if ($q.code -ne 200) { continue }
    $s = ($q.body | ConvertFrom-Json).status.restore
    if ($s -and $s.state -in "done", "failed", "rolled-back") { break }
}
Assert "the instance restore is done" ($s.state -eq "done") "$($s.state): $($s.message)"
$three = CheckRestored "instance restored" $one.my.moves $one.my.moves $one.pg.moves $one.pg.moves

if ($script:fail) { docker logs $name 2>&1 | Select-String "containers|databases" | Select-Object -Last 40 }
Finish
