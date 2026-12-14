#!/bin/bash
# One-command Xaccel -> Master GPU migration (preserves exact Stream IDs, /stream/ID URLs,
# source failover order, SRT/RTMP/HTTP/HLS outputs, logos, DRM, TTML subtitles, profiles).
# Keeps Xaccel installed (stopped & disabled) for instant rollback.
#
# Usage:
#   curl -fsSL https://github.com/abormze/master-gpu/releases/latest/download/migrate-from-xaccel.sh | sudo bash
# Optional env vars:
#   PORT=80            (default: 80)
#   AUTO_START=1       (default: 1 — automatically starts streams that were running in Xaccel)
#   XACCEL_DB=xaccel   (auto-detected if not set)
set -euo pipefail

[ "$(id -u)" = 0 ] || { echo "Run as root (sudo bash)"; exit 1; }
export DEBIAN_FRONTEND=noninteractive

PORT="${PORT:-80}"
AUTO_START="${AUTO_START:-1}"
DIR="/root/mastergpu"
REL="${MG_RELEASE:-https://github.com/abormze/master-gpu/releases/latest/download}"
MTX="v1.9.3"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "[1/5] Detecting Xaccel MySQL database..."
MYSQL_BIN="/opt/xaccel-codec/bin/mysql"
[ -x "$MYSQL_BIN" ] || MYSQL_BIN="mysql"
DB_SOCK="/opt/xaccel-codec/cache/mysql/mysql.sock"
DB_HOST="127.0.0.1"
DB_PORT="3306"
DB_USER="root"
DB_PASS=""
DB_NAME="${XACCEL_DB:-}"

if [ -f /opt/xaccel-codec/conf/gunicorn.conf ] && command -v python3 >/dev/null 2>&1; then
  eval "$(python3 - <<'PY'
import json, shlex
try:
    cfg = json.load(open('/opt/xaccel-codec/conf/gunicorn.conf'))
    m = cfg.get('mysql', {})
    if m.get('password'): print('DB_PASS=' + shlex.quote(str(m['password'])))
    if m.get('username') or m.get('user'): print('DB_USER=' + shlex.quote(str(m.get('username') or m.get('user'))))
    if m.get('database') or m.get('db'): print('DB_NAME=' + shlex.quote(str(m.get('database') or m.get('db'))))
    if m.get('socket'): print('DB_SOCK=' + shlex.quote(str(m['socket'])))
    if m.get('host'): print('DB_HOST=' + shlex.quote(str(m['host'])))
    if m.get('port'): print('DB_PORT=' + shlex.quote(str(m['port'])))
except Exception:
    pass
PY
)"
fi

MYSQL_ARGS=(-B --default-character-set=utf8mb4 -u "$DB_USER")
if [ -S "$DB_SOCK" ]; then
  MYSQL_ARGS+=(-S "$DB_SOCK")
else
  MYSQL_ARGS+=(-h "$DB_HOST" -P "$DB_PORT")
fi

if [ -z "$DB_NAME" ]; then
  DB_NAME="$(MYSQL_PWD="$DB_PASS" "$MYSQL_BIN" "${MYSQL_ARGS[@]}" -N -e "SELECT table_schema FROM information_schema.tables WHERE table_name='stream_config' LIMIT 1;" 2>/dev/null || true)"
fi
if [ -z "$DB_NAME" ]; then
  if MYSQL_PWD="$DB_PASS" "$MYSQL_BIN" "${MYSQL_ARGS[@]}" xaccelcodec -e "SELECT 1 FROM stream_config LIMIT 1;" >/dev/null 2>&1; then
    DB_NAME="xaccelcodec"
  fi
fi
if [ -z "$DB_NAME" ]; then
  echo "ERROR: Could not detect Xaccel MySQL database (table stream_config not found)."
  echo "Check that xaccel-codec MySQL is running ($DB_SOCK)."
  exit 1
fi
echo "      Found Xaccel DB: $DB_NAME (via $MYSQL_BIN)"

echo "[2/5] Exporting Xaccel tables (stream_config, stream_output_config, stream, stream_profile, proxy)..."
DUMP="$TMP/xaccel-export.tsv"
: > "$DUMP"
for tbl in proxy stream stream_config stream_output_config stream_profile; do
  echo "@@@ $tbl" >> "$DUMP"
  MYSQL_PWD="$DB_PASS" "$MYSQL_BIN" "${MYSQL_ARGS[@]}" "$DB_NAME" -e "SELECT * FROM \`$tbl\`;" >> "$DUMP" 2>/dev/null || true
done

echo "[3/5] Installing Master GPU + xaccel-import + mediamtx..."
need=""
for c in ffmpeg curl; do command -v "$c" >/dev/null 2>&1 || need="$need $c"; done
[ -n "$need" ] && { apt-get update -qq; apt-get install -y -qq $need; }

curl -fL --retry 3 -o "$TMP/mastergpu" "$REL/mastergpu-linux-amd64"
curl -fL --retry 3 -o "$TMP/xaccel-import" "$REL/xaccel-import-v2-linux-amd64"
chmod 755 "$TMP/mastergpu" "$TMP/xaccel-import"
"$TMP/mastergpu" -version

systemctl stop mastergpu 2>/dev/null || true
mkdir -p "$DIR/data"
install -m 755 "$TMP/mastergpu" "$DIR/mastergpu"
install -m 755 "$TMP/xaccel-import" "$DIR/xaccel-import"

if [ ! -x "$DIR/mediamtx" ]; then
  curl -fsSL "https://github.com/bluenviron/mediamtx/releases/download/$MTX/mediamtx_${MTX}_linux_amd64.tar.gz" \
    | tar xz -C "$DIR" mediamtx || echo "warning: mediamtx not installed"
fi

echo "[4/5] Importing Xaccel profiles, streams, outputs & logos into Master GPU (preserving exact IDs)..."
"$DIR/xaccel-import" -data "$DIR/data" "$DUMP"

if [ "$PORT" = "80" ] || [ "${STOP_XACCEL:-0}" = "1" ]; then
  echo "[5/5] Stopping Xaccel (kept for rollback) and starting Master GPU on port $PORT..."
  systemctl stop xaccel-codec 2>/dev/null || true
  systemctl disable xaccel-codec 2>/dev/null || true
else
  echo "[5/5] Keeping Xaccel running and starting Master GPU on test port $PORT..."
fi

cat > /etc/systemd/system/mastergpu.service <<UNIT
[Unit]
Description=Master GPU streaming panel
After=network-online.target
Wants=network-online.target

[Service]
Environment=HOME=/root
Environment=CUDA_CACHE_PATH=$DIR/data/cuda-cache
ExecStart=$DIR/mastergpu -dir $DIR/data -listen :$PORT
Restart=always
RestartSec=2
LimitNOFILE=1048576
KillMode=process
TimeoutStopSec=20

[Install]
WantedBy=multi-user.target
UNIT

systemctl daemon-reload
systemctl enable --now mastergpu

for i in $(seq 1 30); do
  curl -fs "http://127.0.0.1:$PORT/api/version" >/dev/null 2>&1 && break
  sleep 1
done

CJ="$TMP/cookies.txt"
PASS="(unchanged)"
if curl -fs -c "$CJ" -H 'Content-Type: application/json' -d '{"username":"admin","password":"admin"}' "http://127.0.0.1:$PORT/api/login" >/dev/null 2>&1; then
  NP="$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 12)"
  if curl -fs -b "$CJ" -H 'Content-Type: application/json' -d "{\"current\":\"admin\",\"username\":\"admin\",\"password\":\"$NP\"}" "http://127.0.0.1:$PORT/api/me/password" >/dev/null 2>&1; then
    PASS="$NP"
  fi
fi

if [ "$AUTO_START" = "1" ] && [ -s "$DIR/data/xaccel-running.txt" ] && [ -s "$CJ" ]; then
  STARTED=0
  while read -r sid; do
    [ -z "$sid" ] && continue
    curl -fs -b "$CJ" -X POST "http://127.0.0.1:$PORT/api/stream/$sid/start" >/dev/null 2>&1 && STARTED=$((STARTED + 1)) || true
  done < "$DIR/data/xaccel-running.txt"
  echo "      Started $STARTED previously-running streams."
fi

IP="$(curl -fs4 --max-time 5 ifconfig.me 2>/dev/null || hostname -I | awk '{print $1}')"
echo ""
echo "========================================================"
echo "  Master GPU ready: http://$IP:$PORT/"
echo "  User: admin    Pass: $PASS"
echo "  Rollback to Xaccel: systemctl stop mastergpu && systemctl start xaccel-codec"
echo "========================================================"
