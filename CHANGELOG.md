# Changelog

All notable changes to Sitebin are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). A version tag `vX.Y.Z` publishes
the images `X.Y.Z` and `X.Y` (and `X.Y.Z-ee` / `X.Y-ee` for the Enterprise
edition) and a GitHub release carrying this section as its notes.

## [1.4.0] - 2026-12-27

Replicas of the MySQL databases of container projects in a cluster, so that a
switchover or a promotion starts from a running copy instead of copied files.

### Before you update

- *(Enterprise)* **In a cluster with container projects**, read
  [Database replicas in cluster mode](docs/cluster-databases.md) before you
  update or go back. After the update a follower copies every MySQL database
  whose project has restarted since, and runs a server for each: check free
  memory and disk. A MySQL database gets new settings at its project's next
  start, and its binary logs are deleted once then. Database copies left over
  from an emergency or a downgrade are deleted after 30 days, counted from the
  first start of this version that finds them; `sitebin cluster status` shows
  the day.

### Added

- *(Enterprise)* **Followers run a replica of each container project's MySQL
  database**, and a switchover or promotion starts from it instead of from
  copied files. A planned switchover loses no committed transaction and ends
  before anything changed if a replica cannot be brought up to date; an
  emergency promotion can lose the last transactions, and events stay off where
  nobody can tell which ones ran. PostgreSQL has no replica. On by default;
  `SITEBIN_CLUSTER_DATABASE_REPLICAS=off` turns it off on a node.
- *(Enterprise)* **`sitebin cluster status` says how each database replica
  is**, why one is missing and whether a node is promotable with it;
  `sitebin cluster replica off|on <site>` switches a site's replicas on a
  follower. The writer mails replicas in trouble, and the console and the
  project's edit page show them.
- *(Enterprise)* **A site whose database is not complete on the new writer is
  held back** from the other nodes, so that none deletes the last good copy.
  `sitebin cluster status` names what ends it, and
  `sitebin cluster replica forget <site>` lets it start without a database that
  no node has.
- *(Enterprise)* **Database copies that are out of use are kept for a
  decision.** `sitebin cluster replica use <site> <copy>` starts a database
  from one, `replica forget <site> <copy>` deletes it. One that waits is
  deleted after 30 days, with a mail when it begins to wait and 7 days before;
  one that the owner's restore or import replaced after 7 days, without mail.
- *(Enterprise)* A backup names the databases that its node does not have in the
  sites' files.

### Changed

- *(Enterprise)* The console asks the operator to sign in again before it makes
  a join token, removes a node or switches the writer: with the password, or at
  the sign-in provider. That counts for ten minutes. The `sitebin cluster`
  command is unchanged.
- *(Enterprise)* `sitebin cluster remove` and the console wait until every other
  node has confirmed the removal, for up to 15 seconds, and name a node that has
  not. The cluster also gets a new CA key, and join tokens made before do not
  work any more. While a node runs an earlier version the old key stays; it is
  replaced once that node is updated. After that no node can go back to an
  earlier version, and none with one can join.
- *(Enterprise)* Removing a node, which replaces the cluster's instance secret,
  starts container projects with a MySQL database that has a replica again once:
  the replicas' passwords come from that secret.
- *(Enterprise)* **A cluster changes what a MySQL project can rely on:**
  durable commits and a GTID binary log are forced, `SET PERSIST` settings are
  not loaded, and no transaction can span InnoDB and MyISAM. A command that
  does not begin with `mysqld` opts out.
- *(Enterprise)* `sitebin cluster leave` also removes the node's database
  replicas, and needs `--delete-copies` while it has database copies that
  nobody decided about. It names the databases that are not in the folder, and
  no project starts with an empty one there. It also works on a node that was
  removed.
- *(Enterprise)* A follower with `SITEBIN_CONTAINERS=off` copies the databases
  as files. As before it cannot become the writer while the writer runs
  containers. Where they are off on all nodes, a switchover is refused until
  the files are complete.
- *(Enterprise)* A restored consistent copy of a database that the database has
  overtaken is not loaded and stays out of the next backup, but is kept for up
  to 30 days, the newest two per service.
- The Backups tab says that backups with the same files share one entry, and
  since when every backup holds them.

### Fixed

- *(Enterprise)* A project whose start fails keeps its services on the edit
  page.
- *(Enterprise)* The console shows a switch of the writer from its first moment
  on, and updates by itself until the nodes are back.
- *(Enterprise)* Restoring an instance also removes the containers of database
  replicas, and in a cluster only those of this node.
- *(Enterprise)* In a cluster, a database that writes all the time no longer
  keeps a follower from being promotable for ever.
- *(Enterprise)* A node that does not have a site yet, or cannot take over its
  changes, passes its visitors on to the writer instead of answering that the
  site is not found or unavailable.
- *(Enterprise)* A visitor who writes through the node a switchover goes to,
  just as the switchover begins, is told to try again instead of having the
  connection cut without an answer.
- *(Enterprise)* During a switchover the former writer goes on answering until
  it ends. For the seconds its successor needs to start, it refused every
  request that still reached it, pages too, instead of answering pages and
  holding writes for the new writer.
- *(Enterprise)* When the writer starts again, after an update for example, the
  other nodes go on answering visitors while they compare their copies with it,
  unless a change has waited for more than 5 seconds. They left the rotation
  until that was done, and as the writer may not answer yet at that moment,
  visitors could get "Temporarily unavailable".
- On a phone, the versions on the Backups tab stand below each other, with both
  buttons on the screen.
- On a phone, the DNS records of a domain that waits for its proof stay inside
  their box instead of widening the page.

## [1.3.0] - 2026-12-26

A/B tests between two sites, webhooks for forms, and consistent copies of the
databases in container sites. A site is deleted whole or stays listed until it
is.

**Before you update:**

- **In a cluster, update the followers first and the writer last.** This
  version changes what a node must know to serve a site: a running A/B test
  gives some visitors another site's files, and a site whose own folder was
  closed is shown to nobody. A follower on an older version therefore applies
  nothing from a writer on this one, not even locks and deletes, and leaves
  the rotation until it is updated. Update every node before you restore a
  backup: a writer on an older version drops the note that a restored
  database still waits for its consistent copy.
- *(Enterprise)* Update the snapshots agent together with the instance. An
  older one does not show which copy of a database a version holds. A Docker
  socket proxy must allow `exec` in containers, and creating, starting,
  waiting for and removing them.
- Form webhooks are on when forms are. If machines in your network have public
  addresses, which is usual with IPv6, name those ranges in
  `SITEBIN_FORMS_WEBHOOK_BLOCK` for the first start of this version, or set
  `SITEBIN_FORMS_WEBHOOKS=false`. In a cluster both settings must be the same
  on every node. While the writer still runs an older version, an updated
  follower that has one of them cannot take over its role.
- *(Enterprise)* Give the container of a cluster node a stop timeout of 150
  seconds (`stop_grace_period: 150s`), see below.
- **Going back to an earlier version** opens closed sites to visitors, shows a deleted site
  of which files remain as locked by the operator, gives every visitor of an
  A/B test the site's own files, and drops a form's webhook with the next
  change of its site. Before you go back:
  - Finish every take-over of version B that was broken off; the test on the
    site's edit page says so. An earlier version serves the mix of both sites'
    files that is there, and says nothing.
  - *(Enterprise)* Start every restored project whose database still waits for
    its consistent copy. An earlier version starts it on the copied files and
    never loads the copy, but keeps it: a whole database as plain text, which
    goes into its backups too. Then stop Sitebin and remove the folders `db-restore` and
    `db-dumps` from the data folder, in a cluster on every node.
  - *(Enterprise)* In a cluster, take the writer back first and the followers
    after it. A follower on an earlier version applies nothing from a writer on this
    version and leaves the rotation.

### Added

- **A/B tests between two of your sites.** Put a change on a second site and
  let part of the first one's visitors see it, at the same address. Sitebin
  counts which version brings more of them to a goal: a page opened, an event
  such as a sent form, or a saved goal. Before the start it says what stands
  in the way, what could spoil the test and how small a difference the test
  could show. The result is a range, not a single number, and may be read at
  any time. End the test by keeping the site as it is, or let version B's
  files replace the site's own; if a server stops while they do, the test says
  so afterwards and is finished with one click.
  The version follows from the visitor's network address, worked out on each
  request: no cookie is set, no address is stored, and everybody behind one
  address gets the same version. Both sites must be plain websites without a
  view password, with statistics turned on for the first one, and with
  accounts both must be trusted. A test pauses by itself while that is not so.
  Both sites say that they are in a test: on the edit page, in the API
  (`ab_test`) and over MCP.
  *(Enterprise)* A plan allows tests with `"ab_tests": true`, together with
  `"analytics": true` and `"trusted": true`; absent means off.
- **Webhooks for forms.** A form can post each submission to a
  [webhook](https://sitebin.io/docs/forms/#webhooks) besides mailing it: a
  signed JSON request with the content of the mail's `submission.json`. It
  works once its owner enters the code its endpoint received. It is set on the
  edit page, in the workspace, through the API (`webhook_url`) or over MCP
  (`manage_form_webhook`). The email is always sent, a submission is never
  stored, and a delivery that fails is repeated twice within about five
  minutes. A webhook is removed when the site moves to another account.
  Requests go to public addresses only, and the log says at startup which
  ranges are closed (`form webhooks`). The signing secrets hang on the instance
  secret: when that is replaced, as it is when a node is removed from a
  cluster, every webhook needs a new secret on its site's edit page.
- *(Enterprise)* **Backups hold a consistent copy of a container site's
  database.** Each running MySQL and PostgreSQL database writes a dump of
  itself while the app goes on, with its users, routines and events, and the
  backup keeps it beside the files. A MyISAM table and a change of a table's
  structure wait until the dump is done. Restoring a version or the whole
  instance rebuilds the database from it before the project starts, and gives
  MySQL a new `server_uuid`. The Backups tab says which copy a version holds,
  and why when there are only the copied files. A database that takes longer
  than ten minutes to dump is tried once a day and has no consistent copy. A
  dump that cannot be made never fails a backup, and one that cannot be loaded
  leaves the project on the copied files, as before, and the project's state
  says so.
  In a cluster this copy stays on the node that took the restore: let the
  project start before you change the writer. `sitebin cluster switch` and the
  console name the sites where one still waits.
- *(Enterprise)* `sitebin databases dump` and `sitebin databases clear`, to run
  before and after another tool copies the data directory. `sitebin backup`
  needs neither.
- *(Enterprise)* **A cluster node that is asked to stop finishes what is open
  on it.** For a restart or an upgrade it leaves the load balancer's rotation
  first, lets downloads and uploads end for up to `SITEBIN_CLUSTER_STOP_GRACE`
  (2 minutes by default, `0` for the old behaviour), and then stops. The
  writer waits at most 10 seconds, because nobody can write until it is back:
  switch to another node first. A node that knows of no other that could serve
  stops at once. Docker kills a container after 10 seconds unless its stop
  timeout is longer.
- The [forms](https://sitebin.io/docs/forms/#captcha-language) captcha speaks
  the page's language: `<html lang="de">` shows it in German, and all of
  ALTCHA's other translations come with it, more than 60 languages and regional
  versions. A page without a language, or with one that has no translation,
  shows English as before. Strings a site sets itself win on its pages in that
  language.
- A folder that cannot be read, because a project took its permissions away,
  can be deleted in the edit page's file list, over the API and with the MCP
  tool `delete_file`. The file list marks it, and an upload or a download that
  fails because of it says what to do.
- `sitebin restore` and an instance restore check the restored Git
  repositories and name the damaged ones. A push does not repair such a
  repository: delete it on the site's edit page and push again from a complete
  clone.
- The operator's console names the sites that the last backup holds without
  their Git repository, and since when.

### Changed

- **Deleted sites of which files remain are listed.** `sitebin list`, the
  account and the console show them as deleted, with the folder that is in the
  way. After the update the cleanup sweep also looks for site folders without
  settings. One that a delete of an earlier version certainly left behind is
  logged and removed; any other is only named, and
  `sitebin delete --force <id>` removes it.
- *(Enterprise)* Where the Docker Engine made folders as root in a project's
  files, Sitebin starts a short-lived container of its own image that gives
  them back. It runs as root, sees the files of that one site and nothing
  else, and has no network.
- In the analytics API, a filter `variant` that names no version of a test is
  refused with 400.
- The published images for arm64 are built and tested on arm64 machines, no
  longer under emulation. A version's tags are set only once the images for
  both platforms have passed.

### Fixed

- **A site is deleted whole, or stays known until it is.** A delete that could
  not remove everything took the site's settings first and left its files on
  the disk, where no list named them and nobody could delete them. Now such a
  site is served to nobody, its domains are free, its owner and the operator
  are told which folder is in the way, and the cleanup sweep tries again until
  it is gone.
- *(Enterprise)* **A volume inside another volume no longer blocks a container
  site.** With `app:/srv` and `data:/srv/var/data`, Docker made the folder
  `app/var` as root, and the site's files could neither be replaced nor
  deleted any more. Sitebin now makes such folders itself.
- *(Enterprise)* An account is not reported as deleted while files of its
  sites are still there. The erasure order is answered with an error that lists
  these sites.
- **An FTP client can no longer close its site's own folder.** The command
  `SITE CHMOD 000 /` was accepted and could not be undone, and from then on
  every backup of the instance failed. It is refused now, and the sweep opens
  a folder closed earlier for Sitebin again. Visitors go on seeing
  nothing of such a site until its owner opens it, on the edit page or with
  `"closed": false` in the API. An agent reads `closed` over MCP.
- A backup holds a site's Git repository as it was at one moment. A push or a
  collection during `sitebin backup` could leave a repository in the archive
  with commits missing, without a message. A repository that never rests, or
  that cannot be read, is left out by name and no longer stops the backup of
  the whole instance.
- *(Enterprise)* In a cluster, a follower no longer takes a Git repository for
  complete that was read in the middle of a push or a collection. A follower
  promoted at that moment could be without a branch, or have one whose commit
  was missing.
- Uploads to a read-only folder and deletes in it no longer fail with an
  internal error, and an atomic upload that includes one no longer stops half
  way.
- Replacing all files changes nothing when something in the site cannot be
  removed. Until now part of the site was gone afterwards. The answer names
  the folder.
- *(Enterprise)* Further addresses of a trusted container site, one per HTTP
  port, get the security headers of a trusted site, like its first address.
  Before, theirs blocked forms and requests to other hosts. Such an address
  can now also be found by search engines and embedded as the first one can. If
  a port is not meant for visitors, take it out of `http:` in the compose
  file, or set a view password, which covers the whole site.
- *(Enterprise)* A project whose start fails keeps the time of its last start.
- A domain that moved to another site stays with that site, also when the one
  that had it before loses its proof, removes the domain or is deleted.
- *(Enterprise)* Restoring an earlier version of a container site no longer
  replaces the files of a project that somebody started in the meantime. The
  restore is refused and changes nothing.
- *(Enterprise)* When a site is deleted, the account log of everybody it was
  shared with says within about an hour that the share has ended. So far it
  said so only when the owner deleted the whole account.
- *(Enterprise)* With `SITEBIN_CONTAINER_QUOTA=on`, Sitebin waits for the
  snapshots agent after a reboot of the host. Before, it logged for every
  container project that its storage limit is not kept, although the file
  system keeps the limits over a reboot. An agent that stays away for more
  than a minute is named once.
- *(Enterprise)* A node that runs while `sitebin cluster leave` takes it out of
  its cluster no longer stops the clean-up half way. A file the node wrote at
  that moment could leave its cluster folder behind and end the command with
  "directory not empty".

## [1.2.4] - 2026-12-25

A security release. One account can no longer use up the certificate orders of
the whole instance, removing a cluster node replaces the instance secret, and
the file system can keep the storage limit of a container site. And when the
disk with the sites is not mounted, Sitebin now waits for it and deletes
nothing. There is one new setting, which is off by default, and the data needs
no migration.

### Before you update

- **Certificate orders.** Names of one account that have no certificate yet are
  now ordered at most 50 times an hour together. If you attach many new names at
  once, look at `SITEBIN_ZONE_NAMES_PER_HOUR`.
- **If you empty `sites/` by hand** to start over, empty `edit-index/` too.
  Otherwise Sitebin takes the sites for missing and makes no new one.
- *(Enterprise)* **Clusters.** Update every node, the followers first and the
  writer last. Only once the writer runs 1.2.4 are the followers' copies safe
  from a writer whose disk with the sites is not mounted.
- *(Enterprise)* **Removing a cluster node** now signs everybody out.
  `sitebin cluster remove --keep-secret` leaves the secret as it is.
- *(Enterprise)* **The storage limit on the file system** is only for those who
  switch it on. It needs the `sitebin agent` of this release on the host.

### Security

- **One account no longer uses up the certificate orders of all.** The
  certificate authority limits the orders of the whole instance. Names of one
  account that have no certificate yet are now ordered at most 50 times an
  hour together, failed tries included, and 5 times an hour each. A name with
  a valid certificate is never held back. The number is
  `SITEBIN_ZONE_NAMES_PER_HOUR`; 0 turns the limit off, as before. Sites
  without an account share the limit by registered domain.
- *(Enterprise)* **Removing a node replaces the cluster's instance secret.**
  The removed node's folder still holds the old one, which signs every sign-in.
  `sitebin cluster remove` and the console now make the writer start again with
  a new one; the other nodes follow, and everybody signs in again. Links in
  form mails already sent stop working too. When another node cannot be reached,
  the secret stays and the answer says how to replace it by hand.
  `--keep-secret` leaves it as it is.
- *(Enterprise)* **The file system can keep the storage limit of a container
  site.** Sitebin adds up a project's files and stops it above its limit, but a
  file the app has deleted and still holds open is in no folder, and so could
  fill the disk of all. With the new setting `SITEBIN_CONTAINER_QUOTA=on` the
  agent on the host sets a project quota for the site's files, and the kernel
  refuses what goes beyond it. The containers of such a project also run with
  Docker's seccomp profile less the calls that take a file out of its quota.
  A replacement that does not fit beside the files a running project holds open
  is refused before anything of the site changes.
  It is off by default and needs `/data` on ext4 with project quotas; see
  [docs/container-quota.md](docs/container-quota.md).

### Fixed

- **Sites that are missing no longer pass for deleted.** When `sites/` was
  empty at the start, because its disk was not mounted or somebody had emptied
  the folder, the sweep removed what finds the sites once they are back: their
  edit links and their custom domains. *(Enterprise)* In a cluster it was worse:
  the followers deleted their copies of all sites. Sitebin now compares `sites/`
  with `edit-index/`. When only the index still names sites, nothing is swept,
  no site is made, `sitebin backup` writes no archive, and a site's address
  answers "temporarily unavailable" instead of "not found". A cluster's writer
  does not start, and a follower in that state is not promoted. Mount the disk
  and start Sitebin again, and all is as before. The log says so, and what to
  do if every site is really gone: empty `edit-index/`.

## [1.2.3] - 2026-12-24

A security release for backups and clusters. What one site's app does to its
files can no longer end the backup or the restore of the whole instance, and a
node removed from a cluster stays out. There is no new setting and the data
needs no migration.

### Before you update

- **Scripts around `sitebin backup` and `sitebin restore`** must know exit
  code 3. The archive is written, or the restore is done, but files of the
  sites it names are missing. Keep such an archive. Every other code but 0
  means that there is none.
- *(Enterprise)* **The snapshots agent on the host** is the same program:
  replace it with the new one and restart it.
- **Clusters.** Update every node, the followers first and the writer last.
  Versions 1.2.2 and 1.2.3 work together meanwhile; a removed node is kept out
  for certain once every node runs 1.2.3.
- *(Enterprise)* **Did you remove a node from a cluster, and is its folder in
  other hands?** It still holds the instance secret. Stop Sitebin on the
  writer, delete `.secret` in its data folder and start it again. It makes a
  new one, the other nodes restart with it and everybody signs in again.

### Security

- **Nothing in one site ends the backup of the others.** A file an app holds
  open for itself or swaps at the wrong moment is left out and named; the
  backup goes on and ends with exit code 3. Files an app closed to everybody
  are named with exit code 0, as before.
- **What one site may cost a backup is bounded.** A file of holes takes no room
  or time beyond what is on the disk, apart from 4 GiB and 3 bytes for each
  byte there. A site may have 4 million files and folders, and 30 minutes, one
  second for each MiB and 10 ms for each name. The time a slow line takes does
  not count. Past a bound, the rest of that site is left out and named.
- **Nothing in one site ends the restore of the others**, neither with
  `sitebin restore` nor from the console. What cannot be written is named, and
  the exit code is 3. A path of any length gets its owner.
- *(Enterprise)* **A node removed from a cluster stays out**, also when a member
  had not heard of the removal. If a member became the writer before it heard
  of one, the error on the other nodes names the command to run there.
  `sitebin cluster remove` and the console say what the removed node still has.
- *(Enterprise)* **One site cannot use up the writer's memory.** A site whose
  list of paths is longer than 256 MiB is not replicated: the writer alone
  serves it, and no follower can take over while it is so.
- *(Enterprise)* **A former writer starts again** when an app has made files of
  its site unreadable. They are left out of the copy it sets aside, and the
  operator's mail says so.
- *(Enterprise)* **Held connections do not keep the health check out**, texts
  from other nodes are shown on the terminal as text, and statistics from
  another node are taken for the last three days only.

### Fixed

- A file that is saved while the backup reads it is in the backup, with its new
  content.
- `sitebin restore` into an existing folder never writes into another name of
  the file it replaces.
- A restore says that files are missing that are nested too deep.

## [1.2.2] - 2026-12-24

A security release. Update soon if people you do not know well can sign up,
upload, push with Git or run containers on your instance. There is no new
setting and the data needs no migration. Read "Before you update" first: some
accounts, projects and settings need a look.

### Before you update

- **Deploy action.** Did you copy `.github/actions/deploy` into a repository,
  or pin it to a tag or a commit? Then update it yourself; only
  `...deploy@main` updates by itself. **Change the edit password of every site
  the action created**: the password stood in the job's log, which in a public
  repository others can read. The owner does it in the account (**Reset edit
  password**). A site without an account cannot get a new one: publish it
  again as a new site and delete the old one.
- *(Enterprise)* **Stripe and Paddle.** The webhook secret
  (`SITEBIN_STRIPE_WEBHOOK_SECRET`, `SITEBIN_PADDLE_WEBHOOK_SECRET`) is
  required with the key. Without it the instance no longer starts.
- *(Enterprise)* **Operators.** The address in `SITEBIN_ADMIN_ACCOUNTS` must be
  verified before it opens the admin console: by the sign-in provider, by
  Sitebin's mail or by a password reset. Without SMTP a password account
  counts as it is. A Microsoft account counts only when
  `SITEBIN_OAUTH_MICROSOFT_TENANT` names one tenant.
- *(Enterprise)* **SaaS Stack.** `SITEBIN_OAUTH_OIDC_DISCOVERY_URL` should end
  in `/api/v1/<SITEBIN_STACK_APP_ID>`, and the container must reach that
  address: the sign-in is now completed there. With another address, people
  who have not accepted the required documents get no new account.
- *(Enterprise)* **Accounts whose plan ended.** A paid plan that the SaaS Stack
  reports as ended, refunded or charged back drops to the default plan at the
  first check after the update, also when it ended long ago. Expiry dates and
  running containers have 30 days of grace from that check, the containers
  with the storage of the old plan; Git, analytics and the account's storage
  follow the new plan at once. After a full refund or a charge-back the
  containers stop at once. A project that stopped is started again by its
  owner once there is a plan.
- *(Enterprise)* **Container projects restart once.** Every running project
  with a volume is created again after the update, one after another. The app
  is away for a moment; a database gets up to a minute to end. A project with
  more than 500,000 files and folders (or one for every 16 KB of its storage,
  if that is more) is stopped. If the log says `a database has its data only in
  a volume of Docker's`, its owner has to export the data, and you must not
  prune Docker's volumes until then.
- *(Enterprise)* **Former container sites.** If a site left container mode and
  has a domain with a path, or views by path are on, change the passwords in
  its compose file.
- **Clusters.** Update every node, the followers first and the writer last. A
  node on an older version keeps the old behaviour.

### Security

- **Files read over WebDAV are never shown as a page by a browser.** They
  arrive as downloads, and a `/dav/` address opened in a browser says that it
  is a network drive. WebDAV clients work as before.
- **The storage limits hold for every upload**, also for uploads that run side
  by side, WebDAV copies and resumed FTP transfers. A file is counted when it
  is finished, and refused then if there is no room.
- **An FTP session ends with the login that opened it**: after a new edit
  password, a transfer, a lock, or when FTP is switched off for the site. A
  site can have eight FTP connections at a time, so that nobody takes them
  all.
- **Slow uploads and Git requests no longer hold up others.** A request takes
  its turn once it has arrived. One account can use all Git processes but one
  while nobody else waits, and at most half of them while somebody does
  (`SITEBIN_GIT_MAX_PROCESSES`).
- **Oversized or specially built input is refused early**: archives, commits,
  settings, headers, form bodies and patterns in analytics settings.
- **An address on a host or in a zone that you use for another site needs your
  consent.** If an admin of a shared site, or somebody with its edit password,
  adds one, it waits until you confirm it or its own DNS record is there.
- **Changes that were still running when a site changed hands, a share ended or
  the edit password was renewed are no longer applied.**
- **The deploy action keeps a new site's edit password out of the log.** The
  action and `scripts/deploy.sh` also leave out `.git`.
- **Limits per client count an IPv6 network (/64) as one client**, not each of
  its addresses.
- **Empty abuse reports no longer use up the limit for real ones.** When a
  limit is reached, the operator gets a mail.
- **The command line shows what strangers wrote as text.** Reports, file names
  and errors can no longer send control characters to your terminal.
- *(Enterprise)* **A container project can no longer place a link where Sitebin
  mounts a folder or serves a file.** A link that is already there is set
  aside before the project starts, and the log says `a link at the top of a
  site's files was set aside`. No app can put one there by itself, so look at
  what that site did.
- *(Enterprise)* **The compose file of a site that left container mode is never
  served**, and a site leaves container mode only while its project is stopped.
- *(Enterprise)* **A project keeps to its plan and its storage at every
  start**, not only at the regular check, and the number of its files and
  folders is bounded. A folder mounted above a database's data path is refused,
  with the right path in the message.
- *(Enterprise)* **A paid plan that has ended, was refunded or charged back
  ends on Sitebin too**, and nobody can pick a plan with admin rights.
- *(Enterprise)* **A sign-in through the SaaS Stack goes through its gateway to
  the end**, and a new account is created only after the required documents
  were accepted. After the stack has a person's data erased, an older access
  token no longer brings the account back.
- *(Enterprise)* **An address counts for an account only once it is
  verified**, in offers, invitations, exports and deletions. A verification
  link asks for the account's password when you are not signed in. A password
  reset also ends the account's API tokens.
- *(Enterprise)* **A site belongs to its account before its files arrive**, so
  the plan's number of sites and a suspension also hold for uploads that are
  still running.
- *(Enterprise)* **Sign-in, sign-up and reset forms are accepted only from the
  instance's own pages**, their cookies belong to the app's own host, and one
  source can no longer use up the sign-in attempts of somebody else's address.
- *(Enterprise)* **Admins of a shared site no longer see figures or addresses
  of your other sites**, and dismissing a site's findings covers only what you
  were shown.
- **An earlier version of a site is given out only to the owner whose time it
  is from**, also after the whole instance was restored to an earlier day.
- No copy of the data that Sitebin keeps itself holds an analytics salt past
  its days.
- Built with Go 1.27.5 and golang.org/x/net 0.64.0, in Sitebin and in its
  Caddy. The DNS plugins have fixed versions.

### Changed

- **Community edition: custom domains given when a site is created are no
  longer attached.** They are part of the Enterprise edition; a warning in the
  answer says so. Attached domains stay. In both editions a creation takes at
  most 50.
- **Uploads and pushes over 256 KB are refused (503) while less than 256 MB is
  free on the data volume.** Large ones need their space twice for a short
  time.
- **The edit password is no longer usable as an output of a job**, because
  GitHub does not hand a masked value to another job. Store it in a later step
  of the same job.
- *(Enterprise)* An app whose response headers are larger than 64 KB gets a
  502.
- *(Enterprise)* The Git tab no longer offers a sign-in with a device code. On
  a machine without a browser, use an API token.
- WebDAV answers "507 Insufficient Storage" with the reason when a site has no
  room.
- Files named like Sitebin's own markers count toward a site's storage when
  they lie in a folder. Nothing is deleted, but a site can turn out to be full.
- A commit with more than 200,000 files and folders shows no file list, and its
  ZIP is refused.
- Page views with a path over 2 KB are not counted on a site with exclude
  patterns.
- A not-found page's name cannot hold `?`, `#`, `{`, `}` or a percent-encoded
  character. One that was set before counts as missing.

### Fixed

- An upload over WebDAV that breaks off, or that is larger than the room left,
  leaves the file it was to replace as it was.
- Switching a site to the File viewer or back happens in full or not at all,
  also when the disk is full or Sitebin ends in the middle.
- What a crash left of an upload in the data folder's `tmp/` is cleared after an
  hour.
- When Git is busy, a push or a clone names the reason instead of "RPC failed".
- An update through the deploy action no longer ends with an error after it
  went through, and view passwords with `;` or spaces arrive unchanged.
- An instance restore that lacks space names the snapshot's largest site.
- *(Enterprise)* A failed connection to the sign-in provider is tried again
  instead of staying until the restart.

## [1.2.1] - 2026-12-23

A security and hardening release. The problems under Security are in every
version from 1.0.0 to 1.2.0. If several accounts run container projects on
your instance, update soon. There is no new setting, the data needs no
migration, and the update itself restarts no running container project. In a
cluster, upgrade the followers first and the writer last; the container
projects run on the writer.

### Security

- *(Enterprise)* **A container project can no longer change its site's
  settings.** Whoever ran a project and could upload to its site was able to
  replace the settings Sitebin keeps for that site, among them its owner, its
  storage limits, the memory and CPU limits an operator gave it and where its
  requests are sent. An upload now writes to the site's files and nowhere
  else. After the update, check that the owner and the limits of your
  container sites are what you expect.
- *(Enterprise)* **A request to a container site reaches only that site's own
  containers**, or gets an error page. Until now another project on the same
  instance could, under certain conditions, answer in its place and see what
  the visitor sent. Running projects are covered from the first request after
  the update.
- *(Enterprise)* **A container project can no longer hold up the instance or
  get around its storage limit.** A named pipe in a project's folders kept
  every request that read it waiting for ever, and a folder that cannot be
  read counted as empty. The file list, downloads, WebDAV, FTP, backups and
  the web server now treat a pipe, a socket or a device as if it were not
  there. A project whose storage cannot be counted at two checks in a row,
  five minutes apart, is stopped, and the edit page names the folder. Nothing
  is deleted.
- *(Enterprise)* **`sitebin restore` over an existing data folder keeps every
  file in its own site.** A link that a container project had made could lead
  restored files into another site or into the site's settings, or end the
  restore. The restored files now take the link's place.
- **Caddy's log no longer holds passwords.** When a client broke off before an
  answer was complete, Caddy logged the whole request. An edit password sent
  as `X-Edit-Password` then stood in the container's log in clear, and so did
  the query, with a download link's ticket for example. Caddy now logs no
  headers and no queries, in both editions; method, host, path, address,
  upstream, status and error stay. Search the log for `X-Edit-Password`
  **before** you update, since re-creating the container deletes the log
  Docker keeps for it, and search the copies you keep elsewhere. Then delete
  those logs. The owner of a site you find gives it a new edit password in
  the account (**Reset edit password**). A site without an account cannot get
  one: publish it again as a new site and delete the old one.
- *(Enterprise)* **An MCP connection that was granted only the write
  permission is not shown what a site holds.** With `sitebin:sites:write`
  alone, the answers of the write tools, some refusals and an upload token
  still showed the site's files and settings. Such a connection now gets the
  outcome of its own call and what it sent, and an upload token it opens can
  upload, create folders and delete, but not list, read, copy or move files.
  The permission still changes the site, so a write can make something public,
  for example by switching to the File viewer, whose page lists the files.
  Connections with both permissions, account API tokens and edit passwords
  work as before.

### Fixed

- After one upload that replaced a site's files, every later upload through
  the API or the edit page was recorded as `replace` in the activity log, on
  every site, until Sitebin restarted. Lines written before the update stay as
  they are.
- A folder that cannot be read no longer counts as empty, and no longer breaks
  a download off in the middle. A container project can make such a folder,
  and so can an FTP client. An upload or a ZIP download is refused with the
  folder's name instead. Replacing all files or restoring an earlier version
  now removes the folder, and it no longer keeps a site from switching to the
  File viewer.
- `sitebin scan` and the check after a visitor's browser reported a blocked
  destination no longer stop at a folder that cannot be read. They read the
  rest and say what they left out.
- A site's storage no longer reads as 0 bytes when a file disappears while it
  is being counted.
- *(Enterprise)* Leaving container mode removes the links, named pipes and
  sockets the project made. The cleanup sweep does the same for sites that
  left it earlier, except locked ones.
- *(Enterprise)* When a site cannot leave container mode, its project runs
  again instead of staying stopped.
- *(Enterprise)* A project that is stopped while Sitebin checks all projects is
  no longer started again.
- *(Enterprise)* After `sitebin restore`, a site that is not in container mode
  holds no links, pipes or sockets, and the command says which sites it
  removed or replaced some in. It also names each site that was in container
  mode before the restore and is not any more: the files its app made
  (databases, keys, `.env` files) are still in it, can be reached by everybody
  and were not scanned. Remove what is not for everybody before you start
  Sitebin.
- A `sitebin restore` that stops names the entry of the archive it stopped at.
- Sitebin's own not-found page sent `Referrer-Policy` twice, with two
  different values, and `X-Content-Type-Options` twice. It now sends each
  once, with `Referrer-Policy: no-referrer`.
- Every route now removes the same internal headers from a visitor's request.
  Paths below `/v/` removed only some of them. No request gained anything by
  the difference.

### Changed

- *(Enterprise)* In a new or changed compose file, a service name can no longer
  start with `sb-` or be a name the instance itself uses, such as its mail
  server's. The message names the service to rename. The file a project last
  ran with is never refused for this, also not after a restart of Sitebin or a
  switch of the cluster's writer. The log names such a project once each time
  Sitebin starts (`keeps a service name`).
- Caddy's log lines hold no request or response headers any more, and
  `?REDACTED` in place of a query. A tool that reads those fields needs a
  change.
- A site's folders can be nested at most 500 deep. An upload, a new folder, a
  move, a copy or the restore of an earlier version that would go deeper is
  refused, whichever way it comes in, and `sitebin restore` leaves such files
  out and names one of them for each site. Deeper folders that a site already
  has, or that a container project makes, stay where they are, but they can be
  missing from backups, and one that lies more than 511 folders deep stops the
  site's uploads and ZIP downloads until it is removed.

## [1.2.0] - 2026-12-22

### Added

- [Cluster mode](https://sitebin.io/docs/cluster/) *(Enterprise)*: several
  instances serve the same sites behind a load balancer. One node, the writer,
  takes every write and the others copy it and answer visitors from their own
  copy. Each node says on a health port of its own whether it should get
  visitors and whether it is the writer. `sitebin cluster switch` hands the
  writer's role to another node while reads go on, `sitebin cluster promote
  --accept-loss` makes a follower the writer when the writer is gone, and a
  former writer that comes back follows the new one and sets aside what the
  cluster did not keep, never merging it. The workspace gains a Cluster view,
  and the operator is mailed when a node falls behind, loses the writer or
  has changes set aside. The `sitebin cluster` commands, the settings and the
  load balancer's configuration are on the docs page.
- In both editions, `SITEBIN_PROXY_FROM` names the load balancers or proxies
  in front of the public ports. Caddy takes a PROXY protocol header from those
  addresses and from nobody else, so visitors keep their own address. A range
  that would trust every address, and an IPv4 address written as IPv6, are
  refused at start.
- In both editions, `SITEBIN_HTTP3=off` serves only HTTP/1.1 and HTTP/2 on the
  TLS port (the default stays `on`). Caddy takes no PROXY header for HTTP/3, so
  an instance with `SITEBIN_PROXY_FROM` and HTTP/3 on warns at start that
  HTTP/3 visitors arrive with the load balancer's address unless UDP reaches
  the instance with the visitor's own.
- In both editions, `SITEBIN_ACME_CA` gets certificates from a private ACME CA
  instead of the public ones, and `SITEBIN_ACME_CA_ROOT` names the root that
  CA's own endpoint is trusted by when the system's roots do not cover it. The
  CA must be an `https://` URL with a host and without a user name or
  password, the root an absolute path to a readable file, and an HTTP-only
  instance refuses both.

### Changed

- In both editions, an FTP client's `SITE CHMOD`, `SITE CHOWN` and `MFMT`
  appear in a site's provenance log as property changes, as WebDAV's do.
- The enterprise image's Caddy carries Sitebin's storage module, which a
  cluster node's Caddy keeps its certificates with. The community image's
  Caddy is unchanged.
- A build with an `EDITION` other than `community` or `enterprise` fails at
  once, instead of building the community edition.

## [1.1.0] - 2026-12-20

Phishing pages that copy a login had two ways past the abuse scanner: a brand
or a language it did not know, and a page with nothing in it but the login.
This release closes both on untrusted sites. Trusted tiers, container sites
and the operator's own sites are not affected, and neither is an instance
without accounts, where every site is trusted.

### Added

- **A warning page.** When a page of an untrusted site asks for a password,
  its visitors first read that anyone can publish such a page and that no bank
  or online service signs them in there, and go on only if they choose to. The
  choice is kept for 12 hours, per site, in a cookie no other site can set.
  Images, scripts and tools are served as before. The warning goes when the
  page does (the cleanup sweep looks every `SITEBIN_CLEANUP_INTERVAL`), when
  the site moves to a trusted tier, or when the operator dismisses the
  finding. The operator hears of warned sites in the hourly digest.
- **Pages that are only a login are held.** A page with a user name, a
  password and next to nothing else to read, which belongs to no larger site,
  is locked on arrival and held for the operator's review like any kit.
- New built-in abuse rules: online banking in several languages, and brands
  spelled with digits for letters ("0ffice"), next to a password field; a
  password form that posts to another host; payment brands in the page title.
- Rules files gain the severity `warn`, the patterns `page:login` and
  `page:password-posts-away`, which judge an HTML page as a whole, and
  `untrusted_only`.
- `sitebin scan` reports which sites' visitors would be warned; with `--lock`
  it sets the warning on sites uploaded before this version.

### Changed

- Untrusted sites carry `X-Robots-Tag: noindex, nofollow` on the addresses
  Sitebin generates (view subdomains and `/v/` paths). Custom domains and
  trusted sites stay open to search engines.

### Fixed

- Without accounts every site is trusted, but the cleanup sweep took that
  away again minutes after creation, and the site was then served with the
  strict content policy meant for untrusted sites (no forms, no requests to
  other hosts). The sweep now leaves the trust in place, and restores it.

## [1.0.2] - 2026-12-03

### Security

- A trusted file site may no longer be framed by another origin. Its policy
  gains `frame-ancestors 'self'`, so no other page can lay it invisibly over
  its own buttons (clickjacking); the site's own pages may still frame each
  other. Untrusted sites keep `frame-ancestors 'none'`, and container sites
  keep the baseline, since an app sends its own policy and may be meant to be
  embedded. A file site that is embedded on another domain on purpose now
  needs a container, or a reverse proxy of your own in front of it.
- Direct Stripe billing (`SITEBIN_BILLING=stripe`) grants a plan only once its
  checkout is paid. A checkout with a delayed payment method (a SEPA debit, a
  bank transfer) completes before the money arrives and could fail afterwards,
  yet it granted the plan at once and kept it. The plan now waits for
  `checkout.session.async_payment_succeeded`; enable that event and
  `checkout.session.async_payment_failed` on the webhook. A subscription whose
  first payment never arrived (`incomplete_expired`) or that is paused loses
  its plan, and so does a paused Paddle subscription.

## [1.0.1] - 2026-12-01

### Changed

- The redirect examples in the edit page's and the workspace's help, and in the
  MCP tool `set_domain_redirect`'s description, use reserved example domains
  (`example.net` → `example.com`) instead of real ones.

### Fixed

- A site's sixth download link, or its upload token past the per-site cap,
  always evicts its oldest one. Links or tokens opened within one clock tick
  (Windows' clock moves in steps of up to 15.6 ms) could evict a newer one and
  keep the oldest open.
- On Windows, an account or ownership record read while it is being replaced
  waits for the replace instead of failing with a sharing violation, and the
  replace waits longer for readers to let go. Under load, a concurrent update
  could fail and its change was lost. Linux was never affected.

## [1.0.0] - 2026-12-01

The first public release of Sitebin: drop files, get a website, on a server of
your own. Everything outside `ee/` is the Community edition under the MIT
licence; `ee/` is the Enterprise edition under the Elastic License 2.0.

### Added

**Publishing and viewing**

- Drop files, a folder or a ZIP from the browser, a script or an AI agent and
  get a site on a random address. No account is needed: an unguessable address
  and a per-site edit password, shown once, are the whole access model.
- Each site is either a web server (static sites and HTML apps, with an optional
  single-page-app fallback) or a file viewer for PDF, Markdown, DOCX, CSV/TSV,
  Jupyter notebooks, images, audio, video and source code.
- An edit page per site with an in-browser editor, ZIP download and staged
  replace, plus an optional view password, expiry date and view counter, and a
  QR code to open the site on a phone.
- Names and tags per site, per-site browser caching rules, not-found pages,
  mailed HTML forms and cookie-free visit statistics.

**Automation**

- A JSON API, deploys from CI with `scripts/deploy.sh` or the bundled GitHub
  Action, and an MCP server at `/mcp` for AI agents.
- WebDAV and FTP access to mount a site as a network drive (FTP is off by
  default), and one Git repository per site for its source.

**Operation**

- One container image: Caddy for TLS, routing and static serving, and a single
  Go backend. One volume holds all state; there is no database, each site is a
  folder with its `meta.json`.
- `sitebin backup` writes the whole data volume to one archive, and every
  upload is scanned for abuse before it is visible.
- Images for `linux/amd64` and `linux/arm64` on `ghcr.io/ittrail/sitebin.io`.

**Enterprise edition** (the `-ee` images; needs a licence key, and runs as
licensed for 90 days from its first start without one)

- Accounts with sign-in by password, Google, Microsoft or any OpenID Connect
  provider, and tiers with quotas, lifetimes and features per plan, billed
  through Stripe, Paddle or the SaaS Stack.
- Custom domains with automatic TLS through Caddy's on-demand issuance.
- Container sites: a Node.js or .NET app with a MySQL or PostgreSQL database.
- The workspace interface, signed-in owners who need no edit password, site
  ownership (adopt, transfer, share) and account API tokens.

The README's "Editions and licences" section lists every Enterprise feature.

Builds before 1.0.0 were published from `main` as `latest` and `sha-<commit>`
and stay available.
