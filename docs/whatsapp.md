# WhatsApp surface: setup and pairing tutorial

Ceraa can answer WhatsApp direct messages with the same agent that serves
Telegram. One daemon, two surfaces, one session store. This file is the
whole tutorial: concepts, first pairing, daily use, and removal.

## 1. No token: how WhatsApp differs from Telegram

A Telegram bot is an account created by BotFather and driven by a token.
WhatsApp has no equivalent. There is no bot token, no BotFather, nothing
to paste into a config file and nothing to rotate.

Instead Ceraa links as a **linked device** on a real phone number, the
same mechanism as WhatsApp Web: scan a QR code once (or type an 8-char
code), and the session keys persist in a SQLite file. Lose the file and
you pair again; that is the whole credential model.

Consequences worth knowing before you start:

- The number Ceraa links to should be a spare, not your main line. The
  link speaks the unofficial Web protocol, and WhatsApp has warned and
  banned accounts for it, including quiet low-volume ones. A spare SIM
  keeps a ban to an inconvenience.
- You talk to Ceraa by messaging the linked number from your own phone.
  Your messages arrive as an ordinary chat; Ceraa replies in the same
  chat. Telegram keeps working exactly as before.
- There is no per-message billing. The official Business API charges per
  reply; this link sends as a normal device and costs nothing beyond the
  inference Ceraa already spends.

## 2. Enable

Three variables, all optional except the first:

| Variable | Meaning | Default |
|---|---|---|
| `CERAA_WHATSAPP_ENABLED` | `true` starts the bridge at boot | off |
| `CERAA_WHATSAPP_ALLOW_JIDS` | Comma-separated JIDs allowed to get runs, e.g. `2348012345678@s.whatsapp.net` | owner-only (see below) |
| `CERAA_WHATSAPP_DB_FILE` | Session database path override | `whatsapp.db` in the Ceraa data dir |
| `CERAA_WHATSAPP_PROJECT` | Work directory for WhatsApp runs | the configured workspace root |

The allow-list deserves a paragraph. With it empty, only the linked
account itself passes, and self-messages never reach the check (own
messages are skipped first), so an empty list effectively serves nobody.
Put your own number in the list or nobody can use the bridge, including
you. A listed number matches on digits across servers, so a move from
`@s.whatsapp.net` to `@lid` cannot lock you out. Strangers get silence:
no run, no reply, one hashed line in the log.

Set the variables where the daemon reads them (the runtime env file),
then restart:

```
ceraa restart
```

A failed WhatsApp start never fails the boot. Telegram keeps running
and the log says why WhatsApp stayed off.

## 3. Pair the number

Open the hub in Telegram, tap **WhatsApp**, then **Link with QR code**.
The daemon reserves a pairing channel and sends QR codes to that chat,
one photo per code, each captioned with its expiry (about a minute for
the first, seconds for reissues). On the spare phone: WhatsApp >
Settings > Linked devices > Link a device, and scan.

When the scan lands, Telegram gets "WhatsApp linked. Message the linked
number to talk to Ceraa." and the hub label flips to "linked". The QR
image is deleted. If the window lapses first, Telegram says so; tap
**Link with QR code** again for a fresh code.

Pairing no longer happens at boot. An enabled but unlinked bridge idles
until the Link button asks, so a restart does not spray QR codes at a
chat that is not watching.

Typing an 8-char pairing code instead of scanning exists in the code
(`RequestPairCode`) but the hub does not offer it yet; QR is the
supported path.

## 4. Verify it works

1. From your own phone, message the linked number: `ping`.
2. Ceraa answers in the same chat. Sessions are per chat
   (`wa-<number>-s.whatsapp.net`), so history stays separate from
   Telegram sessions.
3. Attach a photo with a question. It saves under the files dir and the
   run sees the saved path.
4. While a run is in flight, a second message gets "Ceraa is still
   working on your last message - one moment." One run per chat; the
   old run is never cancelled.

## 5. Limits of this phase

- Direct messages only. Group messages are skipped and logged.
- Text in, text out. Outbound media (photos, files, voice) is not sent
  yet; inbound attachments are saved and read.
- No keepalive yet: WhatsApp sessions do not get the prompt-cache
  refresh Telegram sessions enjoy, so a slow conversation re-bills the
  full prompt more often. No plan mode, no per-chat project, no stop
  command; the busy reply is the only run control.
- `send_media` stays Telegram-bound. If a WhatsApp run reaches for it,
  the file lands in the Telegram owner chat, not WhatsApp.
- Runs publish to the event bus like Telegram runs, so the Mini App
  can see them; permission prompts behave the same way.

## 6. Disable or unlink

- Stop the bridge but keep the session: set
  `CERAA_WHATSAPP_ENABLED` to anything but `true` and restart.
  Pairing survives; re-enabling resumes without a scan, and the hub
  reports "off" while it is disabled.
- Unlink from the hub: tap **WhatsApp**, then **Unlink device**. The
  daemon logs the device out, deletes `whatsapp.db` and returns to the
  idle "not linked" state. Open Linked devices on the phone and remove
  the "Ceraa (Linux)" entry too, so a stale device does not linger.
- Unlink by hand (daemon not running): stop the bridge, delete
  `whatsapp.db` from the Ceraa data dir, then remove the phone entry as
  above.
