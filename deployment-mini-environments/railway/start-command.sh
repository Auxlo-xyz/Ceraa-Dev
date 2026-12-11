sh -c 'echo [boot]-start
mkdir -p /tmp/ocellus-browser
mkdir -p /ceraa-data/.config/ocellus
ln -sfn /tmp/ocellus-browser /ceraa-data/.config/ocellus/browser
mkdir -p /tmp/www
echo [boot]-usage
df -k /ceraa-data 2>/dev/null | tail -1
du -sk /ceraa-data/* /ceraa-data/.[!.]* 2>/dev/null | sort -rn | head -20
avail=$(df -k /ceraa-data 2>/dev/null | tail -1 | tr -s " " | cut -d " " -f4)
echo [boot]-volume-avail-kb=${avail:-unknown}
if [ -n "$avail" ] && [ "$avail" -lt 102400 ]; then
  echo [boot]-low-space-dropping-caches
  rm -rf /ceraa-data/.cache /ceraa-data/.npm /ceraa-data/.yarn /ceraa-data/.foundry
fi
(apt-get update -qq; apt-get install -y -qq --no-install-recommends ca-certificates wget busybox-static openssl) >/tmp/apt.log 2>&1
echo [boot]-apt-rc=$?
if [ ! -f /ceraa-data/config/ceraa/config.json ]; then
  if [ -n "$SEED_URL" ]; then
    echo [boot]-seeding
    wget -q -O /tmp/seed.enc "$SEED_URL"
    echo [boot]-seed-fetch-rc=$?
    echo "$SEED_KEY" | openssl enc -d -aes-256-cbc -pbkdf2 -salt -pass stdin -in /tmp/seed.enc 2>/tmp/seed.err | tar -xzf - -C /ceraa-data
    echo [boot]-seed-rc=$?
    rm -f /tmp/seed.enc
  fi
fi
if [ ! -f /ceraa-data/config/ceraa/bridge-state.json ]; then
  if [ -n "$CERAA_STATE_B64" ]; then
    echo "$CERAA_STATE_B64" | base64 -d > /ceraa-data/config/ceraa/bridge-state.json
    echo [boot]-state-rc=$?
  fi
fi
wget -q -O /tmp/ceraa $CERAA_BIN_URL
echo [boot]-wget-rc=$?
ls -l /tmp/ceraa
chmod +x /tmp/ceraa
echo [boot]-snapshot
if [ ! -f /ceraa-data/.snapshot-session.done ]; then
  SNAP=/tmp/www/ceraa-snap-$(tr -dc a-f0-9 </dev/urandom | head -c32).tgz
  tar -czf "$SNAP" --exclude=config/ceraa/bin -C /ceraa-data sessions files config/ceraa 2>/tmp/snap-err.log
  echo "[boot]-snapshot-rc=$?"
  du -k "$SNAP" 2>/dev/null
  cat /tmp/snap-err.log 2>/dev/null
  touch /ceraa-data/.snapshot-session.done
  (sleep 1800 && rm -f "$SNAP") &
fi
echo [boot]-launching
export HOME=/tmp CERAA_HOME=/ceraa-data/config/ceraa CERAA_SESSION_FILE=/ceraa-data/sessions CERAA_FILES_DIR=/ceraa-data/files CERAA_WORKSPACE_ROOT=/ceraa-data/workspace
(/tmp/ceraa start 2>&1 | tee /tmp/bot.log) & B=$!
(while :; do printf "<html><head><meta http-equiv=refresh content=15></head><body><pre>" > /tmp/www/index.html; tail -c 3000 /tmp/bot.log 2>/dev/null >> /tmp/www/index.html; printf "</pre></body></html>" >> /tmp/www/index.html; sleep 10; done) &
(while :; do
{ echo "=== df ==="; df -h 2>/dev/null; echo "=== du volume top ==="; du -sk /ceraa-data/* /ceraa-data/.[!.]* 2>/dev/null | sort -rn; echo "=== du config ==="; du -sk /ceraa-data/config/ceraa/* 2>/dev/null | sort -rn | head -20; echo "=== du files ==="; du -sk /ceraa-data/files/* 2>/dev/null | sort -rn | head -20; echo "=== du workspace ==="; du -sk /ceraa-data/workspace/* 2>/dev/null | sort -rn | head -20; echo "=== faze store ==="; ls -la /ceraa-data/config/ceraa/faze 2>/dev/null; echo "=== sessions ==="; ls -la /ceraa-data/sessions 2>/dev/null; } > /tmp/www/usage.txt
cp /tmp/bot.log /tmp/www/full.log 2>/dev/null
sleep 60
done) &
busybox httpd -f -p $PORT -h /tmp/www &
wait $B
'
ls /ceraa-data/config/ceraa/ | tr '\n' ' '; echo
