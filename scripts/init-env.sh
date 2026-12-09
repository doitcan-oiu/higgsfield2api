#!/bin/sh
set -eu
umask 077
cd "$(dirname "$0")/.."
if [ -L .env ] || { [ -e .env ] && [ ! -f .env ]; }; then
    echo ".env 必须是普通文件。" >&2
    exit 1
fi
if ! mkdir .env.init.lock 2>/dev/null; then
    echo "另一个初始化操作正在进行，请稍后再试。" >&2
    exit 1
fi
tmp=''
cleanup() {
    if [ -n "$tmp" ]; then rm -f "$tmp"; fi
    rmdir .env.init.lock
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
tmp=$(mktemp ./.env.init.XXXXXXXX)
if [ -f .env ]; then cat .env > "$tmp"; fi
changed=0
for name in H2_API_KEY_POOL H2_ADMIN_KEY H2_POOL_TOKEN; do
    if grep -q "^$name=" "$tmp"; then continue; fi
    value=$(openssl rand -hex 32)
    printf '\n%s=%s\n' "$name" "$value" >> "$tmp"
    changed=1
done
if [ "$changed" = 1 ]; then
    mv -f "$tmp" .env
    tmp=''
fi
chmod 0600 .env
echo "密钥已就绪，现有密钥已保留。"
