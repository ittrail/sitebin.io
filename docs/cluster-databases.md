# Database replicas in cluster mode

*(Enterprise, [cluster mode](https://sitebin.io/docs/cluster/).)* Every follower keeps a
**replica** of each MySQL database of your container projects: a MySQL server of its own that
applies each change of the writer's database as it comes. A switchover or a promotion starts
from it instead of from files that were copied while the database was writing.

PostgreSQL has no replica: its files are copied.

## See what you have

Run `sitebin cluster status` on any node. `--json` gives each reason as a fixed word.

| State | Meaning |
|---|---|
| `replicating` | the replica follows the writer |
| `waiting` | the replica is there and receives nothing, or has not been checked yet |
| `seeding` | a new replica is being made |
| `broken` | the replica cannot go on; Sitebin makes a new one, or goes back to copying the files |
| `none` | the database has no replica; its files are copied |

A follower is **not promotable** while a replica is `broken`, or has been `waiting` or more
than 1 minute behind for longer than 1 minute. A project that is stopped does not count.
A follower with `SITEBIN_CONTAINERS=off` is not promotable while the writer runs containers: as
the writer it would stop every project, and the setting must be the same on every node. Where
containers are off on all nodes, it is not promotable until its files of every database are
complete.

The writer mails the operator when a replica is broken, has no connection or is more than
1 minute behind for 10 minutes (and again when all are well), when it holds a site back for
10 minutes, and when a replica is given up at its memory limit.

To go on without a site's replica on a follower, and to switch it on again:

```bash
sitebin cluster replica off <site>   # its files are copied again; kept copies stay
sitebin cluster replica on <site>    # replicas again; also "try again now"
```

`SITEBIN_CLUSTER_DATABASE_REPLICAS=off` on a node turns replicas off there (`on`, the
default; any other value stops the start). Set on the writer, no follower gets one.
`SITEBIN_CONTAINERS=off` on a follower ends its replicas, too: the databases are copied as
files again.

## Why a database has no replica, or a replica does not go on

### It cannot have one as it is set up

The database runs and its files are copied. Change what is named; it takes effect at the
project's next start.

| Status says | Word | What to do |
|---|---|---|
| PostgreSQL | `postgres` | nothing |
| its command does not start mysqld directly | `wrapper` | start `mysqld` directly, unless you [opted out](#opt-out) on purpose |
| its data is not in a folder of the project | `no-volume` | mount a folder at `/var/lib/mysql`. Without one the database loses its data at every new start, a switchover included |
| another service mounts its data folder, too | `shared-volume` | give the database a folder of its own |
| its command names an init file | `own-init-file` | remove `--init-file` |
| its command names another data folder | `own-datadir` | remove `--datadir` |
| its settings filter what is replicated | `filtered-log` | remove `binlog-do-db`, `binlog-ignore-db` and `replicate-*` |
| its binary log is switched off | `no-binary-log` | remove `skip-log-bin` |
| one of its mounts covers a system folder that a replica needs | `mount-in-the-way` | mount it elsewhere |
| it has tables that are not InnoDB | `not-innodb` | change those tables to InnoDB |
| the project replicates it by itself | `own-replication` | nothing: Sitebin leaves all MySQL databases of this project as they are |
| its command has the server write outside its data folder | `writes-elsewhere` | point those options into the data folder |
| its command has an option that a new server does not know; with loose- before its name the server starts anyway | `unknown-option` | put `loose-` before the option's name |

### Its server does not run with the settings

| Status says | Word | What to do |
|---|---|---|
| it gets the settings for it at the project's next start | `restart-needed` | restart the project when it suits you; an update does it only in the [two cases below](#what-changes-for-a-mysql-project-in-a-cluster) |
| its server runs with other settings than a replica needs | `settings-overridden` | undo the `SET GLOBAL`, then restart the project |
| its server has TLS switched off | `tls-off` | switch TLS on again |
| its server does not start with the settings for it | `settings-refused` | it was started without them. Look in its log, mend the cause, then run `sitebin cluster replica on <site>` on the writer and restart the project. It is also tried again after 7 days, or when the service changes |

### The nodes

| Status says | Word | What to do |
|---|---|---|
| the operator turned it off | `off` | `sitebin cluster replica on <site>`, or unset the setting |
| replicas are turned off on the writer | `writer-off` | unset the setting on the writer |
| the writer runs a version that has no replicas | `writer-too-old` | upgrade the writer |
| its MySQL on the writer is newer than the follower's | `newer-version` | upgrade the follower |
| the project is not running | `stopped` | start the project |
| there is too little free disk space | `no-room` | make room: a new copy needs twice the data's size and 2 GB. The status names kept copies that take room |
| there is too little free memory | `no-memory` | free memory: the replica's [memory limit](#memory-disk-and-limits) must be free |
| the container engine reported an error | `engine` | look in the node's log |
| this node keeps its replicas on another file system than the sites | `other-file-system` | put the whole data folder on one file system |

### The replica itself

| Status says | Word | What to do |
|---|---|---|
| it has no connection to the database on the writer | `no-connection` | see that the writer's database runs and the nodes reach each other |
| the account for it cannot sign in | `no-account` | allow long random passwords in your password policy, then restart the project |
| its server's init_connect fails for the account it signs in with | `init-connect` | make `init_connect` work for every account |
| writes to the writer's database do not end; its disk may be full | `writes-hang` | see [A full disk](#when-the-servers-disk-is-full) |
| the server refused to be copied | `clone-refused` | look in the log of the writer's database |
| the first copy failed several times in a row | `gave-up` | look in the follower's log; it is tried again after an hour, or with `replica on` |
| it holds transactions that the writer's database does not have | `diverged` | a new one is made; the old data is kept, [decide about it](#database-copies-that-are-out-of-use) |
| the writer's database no longer has the log it needs | `log-purged` | nothing: a new one is made |
| it could not apply a change | `applier-error` | nothing: a new one is made. If it repeats, look in the follower's log |
| the kernel ended its server at the memory limit | `memory-limit` | [raise the service's memory limit](#memory-disk-and-limits), or leave it: the files are copied |
| its folder on the writer is empty | `empty` | nothing, until the database has data |

## What a change of the writer guarantees

### A planned switchover (`sitebin cluster switch`)

No committed transaction of a database is lost. The writer stops its projects, and the target
checks that each replica holds exactly what its database had. A database without a replica is
copied as files after its project stopped. If a replica cannot be brought up to date in time,
the switchover ends before anything changed and the projects start again. `--force` does not
change this. A target that is not promotable because of a replica is refused: mend it, or run
`replica off <site>` on that node, which copies the files instead. A target with containers off
is refused with the sites' names while its files of a database are not complete: wait until
they are copied.

Afterwards the old writer keeps its databases and goes on with them as replicas.

### An emergency (`sitebin cluster promote --accept-loss`)

**The last transactions can be lost.** The command lists, before you confirm, which databases
start from a replica, which of those are broken, which start from a hot copy of their files,
and which do not start at all. A replica applies what it had received (waited for at most an
hour) and then becomes the database. What the old writer committed and the replica never
received is gone from this node.

The project's owner reads on the edit page when a database lacks changes, with the number of
transactions where it can be counted. Events stay switched off where nobody can tell which
ones ran before; the owner switches them on with `ALTER EVENT ... ENABLE`. Sitebin's note about
missing changes and events lies on that writer only: if the project has not started there before
the next switchover, the note is lost, so look at `status` first.

Which events were off is what the last check of the writer found, normally at most 30 seconds
before it was lost. **An event that was switched off, or made switched off, after that check runs
again** on the new writer. Look at a database's events after an emergency.

A hot copy may have been taken in the middle of a write. Check such a database, and restore it
from a backup if it matters.

## A site that is held back

After a change of the writer a site's database may not be complete in its files. The writer
then keeps the site's files from the other nodes, and they keep what they have. A planned
switchover waits. `sitebin cluster status` lists such sites, the reason for each, and under the
list what ends it. Follow that. In short:

- If another node still has the data, stop the writer and run
  `sitebin cluster promote --accept-loss` on that node. Everything written since that node's
  last copy is then lost, on every site.
- If no node has it any more, or the files on the writer are the whole database, run
  `sitebin cluster replica forget <site>` on the writer. The project starts with what is there,
  and the other nodes copy that. `--force` for a locked site.
- If you put a database's files back by hand, copy all of it to another folder on the same
  disk first and rename it into place, or stop Sitebin meanwhile.

## Database copies that are out of use

When a replica's data may hold what no other copy has, Sitebin keeps it instead of deleting it.
`sitebin cluster status` lists these copies with their size, why they are kept and the day they
are deleted.

A database copy that waits for your decision is deleted after 30 days, and you get a mail when
it begins to wait and 7 days before; it stays longer only while it is in use, while its site is
locked, or while no node serves that database.

A copy that the owner's own restore or import replaced is deleted after 7 days, without mail.
After one of the three exceptions ends, or after the clock was set ahead, it has 7 more days.
Of the database dumps that a database has overtaken, the newest two per service are kept.
A copy goes at once with its site.

```bash
sitebin cluster replica use <site> <copy>      # on the writer: the database starts from the copy
sitebin cluster replica forget <site> <copy>   # on the node that has it: delete it now
```

**To decide,** read the copy and compare it with the database in use. `use` stops the project,
keeps what the database has now for 30 days, and starts from the copy: everything written
since the copy went out of use is not in it, events stay off, and the followers copy again. It
asks first and is done within a minute, with containers on. To use a copy that lies on a
follower, switch the writer to that node first; this does not move the day. To withdraw a
request that keeps failing, delete
`<data>/cluster/node/replicas/<site>/<folder>/use.json`.

**To read a copy on a follower,** work on a copy of it: a server changes the folder it starts
on.

```bash
cp -a <data>/cluster/node/replicas/<site>/<folder>/<copy> /tmp/look
docker run -d --name look --network none --user "$(stat -c %u:%g /tmp/look)" \
  --tmpfs /var/run/mysqld:mode=1777 -v /tmp/look:/var/lib/mysql \
  mysql:8.4.11 mysqld --skip-replica-start --event-scheduler=OFF
docker exec -it look mysql -u root -p      # the database's own root password
docker rm -f look && rm -rf /tmp/look
```

When an old writer returns after a promotion, what its databases took alone is not among these
copies. It is with the other changes that node sets aside, for 30 days:
`<data>/cluster/diverged/<epoch>-<time>/units/sites/<site>/files/<folder>`. Read it in the same
way, on a copy: its files share their disk space with files in use, so no server must ever
start on them.

A take-over leaves a file `.sitebin-takeover` in a database's folder. Delete it only after the
project's first start on the new writer.

## What changes for a MySQL project in a cluster

A database gets the replication settings at its project's next start. Sitebin starts a project
again for its own reasons in two cases, and the settings come with that start: after an update
from 1.2.2 or older, and when you switch `SITEBIN_CONTAINER_QUOTA` on. At the first start with
them its binary logs are deleted once, and again after a stretch without the settings. A single
instance, and a database that cannot have a replica, start as before.

- **`SET PERSIST` is not loaded.** Put settings into the service's `command` or into a file in
  `/etc/mysql/conf.d`.
- **Durable commits are forced** (`sync_binlog=1`, `innodb_flush_log_at_trx_commit=1`), with
  GTIDs, a row-format binary log and `binlog_error_action=ABORT_SERVER`. Your own values in a
  command or file have no effect. Do not change them with `SET GLOBAL`: Sitebin checks once per
  start.
- **No transaction over InnoDB and MyISAM tables.**
- **Import dumps made with `--set-gtid-purged=OFF`.** A dump with GTIDs switches the binary log
  off for its own import.
- **`SET sql_log_bin=0` hides changes from the replicas.** Nothing reports what is missing.
- **`RESET BINARY LOGS AND GTIDS` makes every replica start over.**
- **Restore an older database on the Backups tab,** not by uploading its folder.
- A database user `sitebin_replica` is created. It stays when the project leaves the cluster;
  after the project's next start outside it, drop it with
  `DROP USER 'sitebin_replica'@'%';`.

### Opt out

A command that does not begin with `mysqld` keeps a database as it was, without a replica:

```yaml
command: sh -c "exec mysqld --performance-schema=OFF --innodb-buffer-pool-size=128M --secure-file-priv=NULL"
```

The options are the ones Sitebin's MySQL image starts with; a command of your own replaces
them. MySQL's image sets up an empty data folder only when the command begins with `mysqld`,
so change the command after the database exists.

## Temporary room, with or without a cluster

A MySQL container has 64 MB of temporary room (`/tmp`): one transaction, sort or index build
cannot use more. Split large imports into smaller transactions. On a cluster, do not work
around it with `SET sql_log_bin=0`.

## When the server's disk is full

This is about the disk of the server, not the storage of a site's plan. A database with a
replica does not go on without its binary log, because the replica would miss those changes.
With `SITEBIN_CONTAINER_QUOTA=on` it can look the same for a project that reaches the limit the
file system keeps for it, before Sitebin has stopped it: make room in the project then.

- **What you see:** pages that save something hang or time out. The Health view shows no free
  space. The database's log says `Disk is full writing` or `Binary logging not possible`, if
  there was still room to write that down.
- **What to do:** make room on the server, or enlarge its disk. Writes that wait go on within
  about a minute. A database that has stopped comes back by itself.
- **What not to do:** don't press Start or Restart while the disk is full. A database cannot
  start without room for a new log file.
- **Afterwards** there is nothing to do. If the database was down for more than 30 minutes,
  its replica is made anew, which needs room on the follower.

## Memory, disk and limits

- A replica runs with the **same memory limit** as its service, and that much must be free on
  the follower. When the kernel ends its server at the limit, Sitebin gives the replica up and
  copies the files. Sitebin never raises a limit: raising the service's limit is your decision,
  and then a new replica is made.
- About **270 MB of memory** per database and follower at rest, up to the limit under large
  transactions.
- A replica applies many small commits more slowly than the primary makes them.
- **Disk:** the data once per follower, twice plus 2 GB while a copy is made, and one day of
  binary log in the project's own storage on the writer.
- Sitebin works on 4 databases at a time, and a follower that is the only one can follow at
  most 256.

## Nodes, networks and the container engine

- Every replica has a Docker network of its own. Docker's default address pools hold about 30
  networks: with more projects and replicas than that, add `default-address-pools` to the
  engine's `daemon.json`.
- A Docker socket proxy must allow the `/exec` routes.
- `sitebin cluster leave` removes the node's replicas. It refuses while the node has kept
  copies, or a complete copy of a database that the writer does not confirm to have;
  `--delete-copies` deletes them.
- **A node that leaves does not take the databases of its replicas along.** `leave` names them,
  and an empty file keeps the place of each folder, so that no project starts with an empty
  database there. To take them along, set `SITEBIN_CLUSTER_DATABASE_REPLICAS=off` on the node,
  wait until `sitebin cluster status` shows `none` for each of them, and leave then. If the node
  has left already, restore the site from a backup, or delete the empty file to start without
  the data. In a new cluster on that folder, `sitebin cluster replica forget <site>` does that.
  The node keeps a list of these databases, also when you restore the whole instance on it. A
  restore onto another machine does not have the list, because no backup holds it.
- After `sitebin cluster remove <node>`, run `sitebin cluster leave` on that node: it takes
  away its replicas and what is left of the cluster. It needs `--delete-copies` if the node had
  replicas, because the writer does not answer it any more. A removed node does not start any
  more, so `docker exec` has nothing to run in: stop it, and run the command in a container of
  its own with the same settings and volumes:

```bash
docker compose stop sitebin
docker compose run --rm sitebin cluster leave --delete-copies
```

- `sitebin cluster remove <node>` first waits, for up to 15 seconds, until every other node has
  confirmed that the node is removed. It names a node that did not, and says what to do. The
  removal stands either way, but do not promote a node that has not confirmed it: it would bring
  the removed node back.
- Removing a node also gives the cluster a new CA key, because the removed node has a copy of the
  old one. Join tokens made before do not work any more. The other nodes keep their certificates,
  and one that was away comes back by itself. While a node runs a version of Sitebin that cannot
  go on with a new CA key, the old one stays: the command names that node, and the writer
  replaces the key by itself once the node is updated. After the key was replaced, such a version
  cannot join the cluster, and a node that goes back to one loses contact with the others.
- Removing a node also gives the cluster a new instance secret, and the replicas' passwords come
  from it. Each project with a database that has a replica starts again once after that, and its
  replicas go on where they were.
- `leave` with containers off, or while the container engine does not answer, leaves the replica
  containers running and prints the commands to remove them:

```bash
docker rm -f $(docker ps -aq --filter label=io.sitebin.replica=true --filter label=io.sitebin.node=<node id>)
docker network prune -f --filter label=io.sitebin.replica=true --filter label=io.sitebin.node=<node id>
```

`sitebin cluster status --json` shows each node's id. Without that filter the commands also hit the
replicas of another Sitebin node on the same container engine.

## Upgrading

Upgrade the followers first and the writer last. After the update each follower makes a replica
of every MySQL database whose project has restarted since, and runs a server for each: check
free memory and disk first.

Beside a writer on this version, a node on 1.3 goes on as before: it copies the databases as
files, and it cannot become the writer until it is upgraded. A node on 1.2 takes nothing over
and is out of the rotation until then.

Database copies left over from an emergency or a downgrade are deleted after 30 days, counted
from the first start of this version that finds them; `sitebin cluster status` shows the day.
One whose container still runs is asked first: if the writer's database has everything in it,
it is deleted after an hour.

## Downgrading

**Before the first step, run `sitebin cluster status`.** Take the writer back first and the
followers after it: the older version cannot take the writer's role over from this one.

- After [the cluster got a new CA key](#nodes-networks-and-the-container-engine), because a node
  was removed, no node can go back: one on an older version loses contact with the others.
- A writer that still holds sites back must not be downgraded. Finish the take-over or decide
  first.
- A follower must not be promoted on an older version before its files are complete there: it
  has none of a database whose replica was in use.
- Versions before 1.2.0 and the community build leave no trace that they ran. After one of
  them, run `replica off` and `replica on` for every site.
- If a project then says `"db" is not a folder` (with your folder's name), do not delete that
  file. Go back to the new version. (On a node that has left its cluster the file has another
  reason: see [Nodes](#nodes-networks-and-the-container-engine).)
- Remove the replica containers by hand, with the commands above.
