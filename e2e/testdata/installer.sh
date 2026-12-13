#!/bin/sh
set -eu
installer="$PWD/../install.sh"
cd "$HOME"
case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) exit 1 ;;
esac
release=lane_linux_$arch
mkdir "$release" bin
printf '#!/bin/sh\necho new\n' > "$release/lane"
tar -czf "$release.tar.gz" "$release"
sha256sum "$release.tar.gz" > SHA256SUMS
echo old > bin/lane

cat > getcap <<'SH'
#!/bin/sh
[ "$scenario" != legacy ] || exit 0
if [ "$scenario" = custom ]; then echo "$1 cap_net_bind_service,cap_net_raw=ep"; exit 0; fi
if [ "$1" = "$HOME/bin/lane" ] || [ -f "$1.granted" ]; then
    echo "$1 cap_net_bind_service=ep"
fi
SH
cat > sudo <<'SH'
#!/bin/sh
set -eu
test "$1 $2" = "setcap cap_net_bind_service=ep"
test "$(cat bin/lane)" = old
test "$("$3" version)" = new
[ "$scenario" != denied ] || exit 1
[ "$scenario" != unverified ] || exit 0
touch "$3.granted"
echo granted >> events
SH
cat > systemctl <<'SH'
#!/bin/sh
[ "$scenario" != fresh ] || exit 3
case "$2" in
    show) echo "path=$HOME/bin/lane " ;;
    restart) echo restarted >> events ;;
esac
SH
chmod +x getcap sudo systemctl
export scenario="$1"
if [ "$scenario" = fresh ]; then rm bin/lane; fi
if [ "$scenario" = unverified ] || [ "$scenario" = denied ] || [ "$scenario" = custom ]; then
    if sh "$installer"; then exit 1; fi
    test "$(cat bin/lane)" = old
    test ! -f events
    exit 0
fi
sh "$installer"
test "$(bin/lane version)" = new
if [ "$scenario" = fresh ]; then test ! -f events; exit 0; fi
if [ "$scenario" = legacy ]; then test "$(cat events)" = restarted; exit 0; fi
test "$(cat events)" = "granted
restarted"
