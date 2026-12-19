// Node test for the wake splash: BIP-340 vector, event shape, publish
// timing, probe retry, redirect with Telegram fragment intact, theme,
// and refusal of bad origins and relays. Run: node ceraa-wake-splash.test.mjs
import { createRequire } from "node:module";
import assert from "node:assert";

const require = createRequire(import.meta.url);
const nostr = require("./ceraa-nostr.js");

// BIP-340 test vector 0.
const secret = nostr.hexToBytes("0000000000000000000000000000000000000000000000000000000000000003");
assert.equal(nostr.pubkeyFromSecret(secret),
  "f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9");
assert.equal(nostr.bytesToHex(nostr.schnorrSign(secret, new Uint8Array(32), new Uint8Array(32))),
  "e907831f80848d1069a5371b402410364bdf1c5f8307b0084c55f1ce2dca821525f66a4a85ea8b71e482a74f382d2ce5ebeee8fdb2172f477df4900d310536c0");
assert.equal(nostr.bytesToHex(nostr.sha256(new TextEncoder().encode("abc"))),
  "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad");

// Signed wake event verifies and carries the tag.
const tag = "ceraa-wake-0123456789abcdef0123456789abcdef0123";
const ev = nostr.signWakeEvent(tag, 24134, 1766000000);
assert.equal(ev.kind, 24134);
assert.deepEqual(ev.tags, [["t", tag]]);
assert.ok(nostr.schnorrVerify(nostr.hexToBytes(ev.pubkey), nostr.hexToBytes(ev.id), nostr.hexToBytes(ev.sig)));

// Splash flow with stubbed browser globals.
const sent = [];
let probes = 0;
let redirected = "";
globalThis.CeraaNostr = nostr;
globalThis.location = {
  search: "?tag=" + tag +
    "&origin=" + encodeURIComponent("https://miniapp.abc123.opentunnel.xyz") +
    "&relays=" + encodeURIComponent("wss://relay.example,wss://relay2.example,https://evil.example"),
  hash: "#tgWebAppData=abc%3D&tgWebAppThemeParams=" + encodeURIComponent('{"bg_color":"#0a0a0c"}'),
  replace(url) { redirected = url; },
};
globalThis.WebSocket = class {
  constructor(url) { this.url = url; setTimeout(() => this.onopen && this.onopen(), 1); }
  send(frame) { sent.push({ url: this.url, frame: JSON.parse(frame) }); }
  close() {}
};
globalThis.Image = class {
  set src(_v) {
    probes++;
    // Fail twice (tunnel asleep), then answer.
    setTimeout(() => (probes < 3 ? this.onerror() : this.onload()), 1);
  }
};
const wake = require("./ceraa-wake-splash.js");
assert.equal(wake.theme(), "dark");
assert.equal(wake.validOrigin("https://evil.example"), null);
assert.equal(wake.validOrigin("https://miniapp.abc123.opentunnel.xyz"), "https://miniapp.abc123.opentunnel.xyz");
assert.deepEqual(wake.validRelays("wss://a.example,ws://b.example,https://c.example"), ["wss://a.example"]);

const statuses = [];
await new Promise((resolve) => {
  wake.start({
    publishAtMs: 10,
    republishAtMs: 60000,
    timeoutMs: 5000,
    onStatus: (s) => { statuses.push(s); if (s.startsWith("Opening")) resolve(); },
    onTimeout: () => resolve(),
  });
  setTimeout(resolve, 3000);
});
assert.ok(sent.length >= 2, "published to both valid relays, got " + sent.length);
for (const { frame } of sent) {
  assert.equal(frame[0], "EVENT");
  assert.equal(frame[1].kind, 24134);
  assert.deepEqual(frame[1].tags, [["t", tag]]);
  assert.ok(nostr.schnorrVerify(
    nostr.hexToBytes(frame[1].pubkey), nostr.hexToBytes(frame[1].id), nostr.hexToBytes(frame[1].sig)));
}
assert.equal(redirected,
  "https://miniapp.abc123.opentunnel.xyz/#tgWebAppData=abc%3D&tgWebAppThemeParams=" +
  encodeURIComponent('{"bg_color":"#0a0a0c"}'));
console.log("wake splash test ok: vector, event, publish x" + sent.length + ", probes " + probes + ", redirect with fragment");
