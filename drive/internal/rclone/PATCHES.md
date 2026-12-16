# Parts of rclone

These folders are copied from [rclone](https://rclone.org) v1.76.1, which is under the MIT license (see LICENSE). The
commit that added them has the files as rclone has them; what was changed since is in the history and listed here.

| Folder | From |
|---|---|
| `ranges` | `lib/ranges` |
| `osfile` | `lib/file` (files that may be renamed while they are open, and long paths, on Windows) |
| `diskusage` | `lib/diskusage` |
| `fuse` | `cmd/mount` (Linux) |
| `winfsp` | `cmd/cmount` (Windows) |
