#!/bin/sh
# Run inside an isolated Linux container or VM from the repository root.
set -eu

apk add --no-cache qemu-system-x86_64 linux-virt busybox-static e2fsprogs cpio >/dev/null
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/root/bin" "$work/root/dev" "$work/root/proc" "$work/root/sys" "$work/root/disk" "$work/root/lib"
cp /bin/busybox.static "$work/root/bin/busybox"
ln -s busybox "$work/root/bin/sh"
cp -r /lib/modules "$work/root/lib/"
if [ "${1:-}" = auth ]; then
    CGO_ENABLED=0 go test -c -o "$work/root/auth-test" ./internal/operatorauth
elif [ "${1:-}" = checkpoint ]; then
    apk --root "$work/root" --initdb --no-cache --no-scripts \
        --repositories-file /etc/apk/repositories --keys-dir /etc/apk/keys add python3 >/dev/null
    cp deploy/checkpoint_resources.py deploy/test-checkpoint-guest.py "$work/root/"
else
    CGO_ENABLED=0 go test -c -o "$work/root/spool-test" ./internal/telemetry
fi

cat > "$work/root/init" <<'EOF'
#!/bin/sh
set -eu
bb=/bin/busybox
$bb mount -t devtmpfs devtmpfs /dev
$bb mount -t proc proc /proc
$bb mount -t sysfs sysfs /sys
$bb modprobe virtio_pci
$bb modprobe virtio_blk
$bb modprobe ext4
$bb modprobe quota_v2
for arg in $($bb cat /proc/cmdline); do
    case "$arg" in
        stage=*) export CAUSALATCH_GUEST_STAGE="${arg#stage=}" ;;
    esac
done
case "$CAUSALATCH_GUEST_STAGE" in
    quota) $bb mount -t ext4 -o usrquota /dev/vda /disk ;;
    *) $bb mount -t ext4 /dev/vda /disk ;;
esac
if [ ! -d /disk/spool ]; then
    $bb mkdir -m 700 /disk/spool
    $bb sync
fi
case "$CAUSALATCH_GUEST_STAGE" in
    checkpoint-*) /usr/bin/python3 -B /test-checkpoint-guest.py ;;
    auth-*) /auth-test -test.v -test.run='^TestOperatorAuthGuestPowerLoss$' ;;
    *) /spool-test -test.v -test.run='^TestDurable(GuestPowerLoss|DedicatedFilesystemQuota)$' ;;
esac
$bb poweroff -f
EOF
chmod 0755 "$work/root/init"
(cd "$work/root" && find . | cpio --quiet -o -H newc | gzip -1 > "$work/guest.gz")

boot() {
    stage=$1 disk=$2 receipt=$3
    log="$work/$stage.log"
    qemu-system-x86_64 -accel tcg -m 384M -nographic -no-reboot -nic none \
        -kernel /boot/vmlinuz-virt -initrd "$work/guest.gz" \
        -append "console=ttyS0 quiet panic=1 stage=$stage" \
        -drive "file=$disk,format=raw,if=virtio,cache=none" > "$log" 2>&1 &
    guest=$!
    for second in $(seq 1 90); do
        if tr -d '\000\r' < "$log" | grep -Fq -- "$receipt"; then
            case "$stage" in
                before|after|checkpoint-interrupt|checkpoint-cleanup|auth-cut-*) kill -KILL "$guest" ;;
            esac
            wait "$guest" || case "$stage" in before|after|checkpoint-interrupt|checkpoint-cleanup|auth-cut-*) : ;; *) cat "$log"; return 1 ;; esac
            printf '%s\n' "$receipt"
            return 0
        fi
        if ! kill -0 "$guest" 2>/dev/null; then
            break
        fi
        sleep 1
    done
    kill -KILL "$guest" 2>/dev/null || true
    wait "$guest" 2>/dev/null || true
    cat "$log"
    return 1
}

if [ "${1:-}" = auth ]; then
    for point in synced renamed directory-synced database-committed; do
        disk="$work/auth-$point.img"
        truncate -s 128M "$disk"
        mkfs.ext4 -q -F "$disk"
        boot "auth-cut-$point" "$disk" "CAUSALATCH_GUEST_CUT_auth-cut-$point"
        boot "auth-recover-$point" "$disk" "CAUSALATCH_GUEST_OK_auth-recover-$point"
    done
    exit 0
fi

if [ "${1:-}" = checkpoint ]; then
    disk="$work/checkpoint.img"
    truncate -s 128M "$disk"
    mkfs.ext4 -q -F "$disk"
    boot checkpoint-interrupt "$disk" CAUSALATCH_GUEST_CUT_checkpoint
    boot checkpoint-cleanup "$disk" CAUSALATCH_GUEST_CUT_checkpoint-cleanup
    boot checkpoint-recover "$disk" CAUSALATCH_GUEST_OK_checkpoint-recover
    exit 0
fi

if [ "${1:-}" != quota ]; then
    for stage in before after; do
        disk="$work/$stage.img"
        truncate -s 128M "$disk"
        mkfs.ext4 -q -F "$disk"
        boot "$stage" "$disk" "CAUSALATCH_GUEST_CUT_$stage"
        boot "recover-$stage" "$disk" "CAUSALATCH_GUEST_OK_recover-$stage"
    done
fi
disk="$work/quota.img"
truncate -s 128M "$disk"
mkfs.ext4 -q -F -O quota -E quotatype=usrquota "$disk"
boot quota "$disk" CAUSALATCH_GUEST_OK_quota
grep 'kernel EDQUOT confirmed' "$work/quota.log"
