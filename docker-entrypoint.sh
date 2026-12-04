#!/bin/sh
# The container starts as root (see the Dockerfile's USER comment) so this
# script can remap the `ama` user to the host's PUID/PGID before dropping
# privileges. No uid/gid baked in at build time can match every host — a
# root-owned NAS mount, a second local account, a distro whose id allocation
# differs — so the remap has to happen here instead. Defaults to 1000:1000,
# the image's baked-in `ama` user, when PUID/PGID are unset.
set -eu

PUID="${PUID:-1000}"
PGID="${PGID:-1000}"

if [ "$(id -u ama)" != "$PUID" ]; then
    usermod -o -u "$PUID" ama
fi
if [ "$(getent group ama | cut -d: -f3)" != "$PGID" ]; then
    groupmod -o -g "$PGID" ama
fi

# Only ama's own directories are re-owned here, not /media/library: that is
# normally a large bind-mounted library, and a recursive chown of it on every
# container start would be slow and is the operator's call, not this image's.
# Match PUID/PGID to whatever already owns the library on the host instead
# (see docs/CONFIG.md).
chown -R ama:ama /home/ama /config

# MakeMKV EULA gate (#64). The image ships makemkvcon off PATH; it is
# only made available once the user has accepted the EULA. Without it the
# daemon still runs (CD ripping works); it detects the missing makemkvcon at
# startup, disables Blu-ray (log + web UI banner), and rejects Blu-ray discs.
if [ -x /opt/makemkv/bin/makemkvcon ]; then
    if [ "${AMA_MAKEMKV_ACCEPT_EULA:-no}" = "yes" ]; then
        PATH="/opt/makemkv/bin:$PATH"
        export PATH
    else
        echo "ama: MakeMKV EULA not accepted — Blu-ray ripping disabled." >&2
        echo "     Read /opt/makemkv/share/doc/makemkv/EULA, then set AMA_MAKEMKV_ACCEPT_EULA=yes." >&2
    fi
fi

# Carry compose `group_add:` GIDs (e.g. the host's cdrom/optical GID) over to
# ama. They are supplementary groups of this root process only; gosu rebuilds
# the group list from /etc/group, so ama must be a member there. GIDs with no
# name in the image get a placeholder group.
for gid in $(id -G); do
    [ "$gid" = 0 ] && continue
    name="$(getent group "$gid" | cut -d: -f1)"
    if [ -z "$name" ]; then
        name="host-$gid"
        groupadd -g "$gid" "$name"
    fi
    usermod -aG "$name" ama
done

# Bare user, not ama:ama — gosu only loads supplementary groups (cdrom,
# video, the group_add GIDs above) when no group is given explicitly.
exec gosu ama "$@"
