#!/bin/sh
if [ "$#" -eq 0 ]; then
    echo "usage: gh-sr private loopback wrapper COMMAND [ARG ...]" >&2
    exit 2
fi

exec bwrap --unshare-net --bind / / --dev-bind /dev /dev -- "$@"
