# Storage limits the file system keeps

*(Enterprise, container sites)*

Sitebin adds up the files of every container project at its start and every
five minutes, and stops one above its storage limit. A file that an app has
deleted and still holds open is in no folder and in no sum, yet it takes its
place on the disk. With `SITEBIN_CONTAINER_QUOTA=on` the file system counts too
and refuses the write.

Sitebin's own check stays and comes first: it tells the owner why. The file
system's limit is a safety net a little above it. Where the file system cannot
keep a limit, Sitebin's check goes on alone.

**Only container sites need it.** What gets into any other site goes through
Sitebin: uploads, WebDAV, FTP, Git, MCP. It measures what comes in and refuses
what does not fit. In a container the app itself writes to the disk, and
Sitebin can only add up afterwards.

## What it needs

- The data directory on **ext4 with project quotas**, mounted with `prjquota`.
  A disk of its own is the simplest way. Mount it at the folder **above** the
  data directory: an instance restore puts the restored data in the place of
  the old by renaming folders, which a mount point does not let it do.

  ```bash
  mkfs.ext4 -O quota,project /dev/<disk>
  # /etc/fstab, for the data in /opt/sitebin/data
  UUID=<uuid>  /opt/sitebin  ext4  defaults,prjquota  0 2
  ```

  An existing ext4 takes the features with
  `tune2fs -O project,quota /dev/<disk>`, while it is not mounted.
- The kernel module **`quota_v2`**: `modprobe quota_v2` says nothing when it is
  there. Without it such a file system does not mount. Ubuntu's kernel for
  virtual machines and cloud images (`linux-image-virtual`) comes without it.
  `apt install linux-image-extra-virtual` and a reboot bring it, with every
  later kernel too. Install it before you move the data.
- **`sitebin agent`** of this version on the host, as root: setting a quota is
  not a right Sitebin's container should have. `SITEBIN_SNAPSHOTS_AGENT` names
  its socket. Linux 5.14 or newer.
- Docker without `userns-remap` and not rootless: in a user namespace of its
  own, Sitebin may not move an upload into a site with a quota.

Then set `SITEBIN_CONTAINER_QUOTA=on` and start Sitebin again. Without
`SITEBIN_SNAPSHOTS_AGENT` it does not start.

## What happens

- Before each start of a project, and within five minutes of a change of its
  owner's plan, Sitebin
  asks the agent for the limit. It covers the site's files, not Sitebin's own
  records beside them. A site without a storage limit in its plan has none here
  either.
- The limit is above the plan's: a tenth, plus one disk block (4 KB) for every
  file the project may have. So Sitebin's own check, which tells the owner why,
  comes first.
- The containers of a project with a limit run with Docker's default seccomp
  profile, less the calls with which a file's owner takes it out of a quota.
  Projects that already run are created again once, one after another.
- Folders nested more than 512 deep, or more than twice the entries the plan
  allows, cannot be counted. A project with such files does not start, and its
  edit page says why.
- An upload that no longer fits is answered as one over the site's size limit.
  While a project runs, the files it holds open count on after they are deleted.
  So a replacement of the whole site, or an atomic upload, that does not fit
  beside them is refused before anything changes: stop the project first. A
  single file is written beside the one it replaces and needs room for both.
- While a database is rebuilt from the consistent copy in a backup, its new
  files lie outside the site's and do not count; Sitebin bounds them itself.
  They count from the moment they take the place of the copied ones. If they do
  not fit, the project does not start, and its edit page says so.
- A symbolic link or a socket that was there before the limit cannot be renamed
  in place (`EXDEV`). `mv` and npm then make it anew, and so does deleting it;
  new ones are not affected.
- When the agent does not answer, or the file system keeps no quotas, projects
  start all the same. The log says once per site
  `the file system does not keep a project's storage limit`, and Sitebin asks
  again every five minutes.
- After a boot of the host Sitebin may be up before the agent. It waits a minute
  for it without a line in the log, then says once
  `the host's agent does not answer` and asks again every minute. Limits set
  before stay in force all the while: the file system keeps them over a reboot.

To switch it off, remove the setting and start Sitebin again while the agent
runs: Sitebin has every limit taken away, and a project runs without the
profile from its next start on.

In a cluster only the writer keeps limits, and any node may become the writer: give
every node such a disk, the agent and the setting. `sitebin cluster status` names a
node whose setting differs (`containers`).

A node's replica of a project's database lies outside the site's files: no storage
limit covers it, on the file system or in Sitebin's sums. A new writer puts it among
the files without a limit in the way, so that nothing of the database is lost, and
the project's start then sets the limit again. If the files are over the plan by
then, the project does not start and its edit page says so.

`repquota -P /opt/sitebin` shows what is set.
