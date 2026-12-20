# iSCSI server plan

The initial target is each registered ISO as a read-only iSCSI LUN. Writable
targets use VHD or VHDX files (fixed or dynamic layouts), so the same service
can support diskless clients after ISO access works reliably.

## First milestone: read-only ISO targets

- Give every image a stable IQN derived from its image ID.
- Serve SendTargets discovery and SCSI reads from the original ISO file.
- Present ISO media as read-only CD-ROM LUNs, with capacity and inquiry data
  matching the ISO's 2048-byte sectors.
- Add an iSCSI page that reports the listener, target IQNs, and connection
  strings. Start the listener only while Bootbeam is serving PXE clients and at
  least one image is registered.
- Expose ISO targets in the iPXE SAN URI list. ISO media stays read-only.

## Writable disk targets

- Create managed fixed VHD, dynamic VHD (2 MB blocks) or dynamic VHDX (2 MB
  blocks) files, or link an existing fixed/dynamic VHD or fixed/dynamic VHDX
  image as a stable read-only base target. Dynamic images are sparse on Windows
  and grow only as blocks are written. Differencing disks with a parent, VHDX
  images with an active (unflushed) log, and images using unsupported required
  metadata, regions, block sizes or logical sector sizes are rejected with a
  clear error. Fixed VHDX images are accepted as linked read-only bases only;
  writes never allocate missing blocks in them.
- Give each client MAC a persistent copy-on-write overlay so clients share the
  base while keeping separate writes.
- Keep writable targets separate from ISO files; do not allow writes to an ISO
  target.
- Provide explicit create, resize, detach, and delete actions in the UI. Only
  managed fixed VHD disks can be resized in place; resizing dynamic VHD/VHDX
  disks or linked images is rejected, so create a larger disk and register it
  separately.

## Protocol and access boundaries

- Implement the iSCSI target in Go so the same server works on Windows, Linux,
  and macOS without relying on a platform-specific target service.
- Start with the login, discovery, and SCSI commands needed by common initiators
  and iPXE. Reject unsupported writes and commands with proper SCSI sense data.
- Bind to the selected PXE network interfaces. CHAP authentication is still
  needed before exposing writable disks to an untrusted network.
- Keep the existing HTTP, SMB, and NFS boot paths independent of iSCSI.

Virtual disks expose a read-only VHD or VHDX base and a writable
copy-on-write overlay per client MAC. Disks are selectable in the PXE menu
through iPXE SAN boot.
Verify against real initiators before relying on it for production boot.

## Client overlays

- Each overlay is a 64 KB-block copy-on-write file (`overlays/<disk>/<mac>.cow`).
  On Windows it is marked sparse before it is extended to full disk size, and
  existing non-sparse overlays are converted at startup or when first opened.
  Only blocks the client has written occupy disk space.
- An overlay with zero changed blocks is deleted automatically when its iSCSI
  session closes, and left-over empty overlays are removed at startup. A client
  that connects but never writes therefore leaves no file behind.
- The Disks page lists every client overlay with its changed size and whether
  it is in use. Two actions are available when no iSCSI client has the disk
  open:
  - **Save to image** copies the mapped 64 KB blocks into the disk's managed
    VHD or VHDX base (fixed VHD, dynamic VHD or dynamic VHDX) and deletes the
    overlay, so the next boot starts a fresh overlay from the updated image.
    This is intended for building a Windows image.
  - **Discard** deletes the overlay without changing the base image.
- Saving is refused for linked VHD/VHDX sources (treated as read-only), while
  another update is running, or while any iSCSI client has the disk or one of
  its overlays open. Other clients' overlays keep their saved blocks; on a
  future boot, blocks they never wrote come from the updated base.
- The copy is idempotent: if saving is interrupted after writing part of the
  base, the overlay stays in place and saving again rewrites the same blocks.
  A write to an unallocated block of a fixed VHDX base is rejected instead of
  allocating it.
