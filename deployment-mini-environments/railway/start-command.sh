sh -c 'echo [boot]-start
mkdir -p /tmp/ocellus-browser
mkdir -p /ceraa-data/.config/ocellus
ln -sfn /tmp/ocellus-browser /ceraa-data/.config/ocellus/browser
mkdir -p /tmp/www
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
echo [boot]-launching
export HOME=/ceraa-data CERAA_HOME=/ceraa-data/config/ceraa CERAA_SESSION_FILE=/ceraa-data/sessions CERAA_FILES_DIR=/ceraa-data/files CERAA_WORKSPACE_ROOT=/ceraa-data/workspace
(/tmp/ceraa start 2>&1 | tee /tmp/bot.log) & B=$!
(while :; do printf "<html><head><meta http-equiv=refresh content=15></head><body><pre>" > /tmp/www/index.html; tail -c 3000 /tmp/bot.log 2>/dev/null >> /tmp/www/index.html; printf "</pre></body></html>" >> /tmp/www/index.html; sleep 10; done) &
busybox httpd -f -p $PORT -h /tmp/www &
wait $B
'
ls /ceraa-data/config/ceraa/ | tr '\n' ' '; echo
