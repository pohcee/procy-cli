# Parts of rclone

These folders are copied from [rclone](https://rclone.org) v1.76.1, which is under the MIT license (see LICENSE). The
commit that added them has the files as rclone has them; each change since then is a commit of its own.

| Folder | From | Changed |
|---|---|---|
| `ranges` | `lib/ranges` | nothing |
| `diskusage` | `lib/diskusage` | nothing |
| `osfile` | `lib/file` | the name of the package |
| `fuse` | `cmd/mount` (Linux) | uses our `internal/vfs` instead of rclone's; without links, extended attributes, logs and options that we don't have; `fsync` writes to the disk of this computer instead of doing nothing; the vfs is told which program asks; `ftruncate` goes to the open file, not to the one that has its name now; an option lets other accounts use the mount (`allow_other`), and then files and folders are writable by the group too; files say that they can't be polled (`ENOSYS`), so the kernel stops asking |
| `winfsp` | `cmd/cmount` (Windows) | the same, and: only Windows; names that Windows can't have are translated; always a network drive with a letter; no DLLs from the program's own folder; a program hears at once if a file can't be deleted |

## Why not rclone's VFS

A save must never be lost, nor replace what somebody else wrote. rclone's `vfs` and `vfscache` would need changes in
most of their files for that, so `internal/vfs` and `internal/cache` are our own. What was found in rclone:

- The cache has files with the names of the remote ones, and renames them along with those. On Windows this fails while a
  program or a virus scanner has one open, and rclone only logs it: the save is lost. Here they have numbers for names and
  are never moved.
- Nothing notes which version of a file a program had opened, so a save replaces whatever is there.
- The notes about a file aren't written in one step, and the cache forgets a changed file before its removal is confirmed.
- Locks are held during requests, so one slow file stops programs that use others.
