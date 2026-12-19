// Minimal Nostr event signing for the Ceraa wake splash: SHA-256 and
// BIP-340 Schnorr over secp256k1, vendored in one file, no CDN, no
// dependencies. The splash signs with a throwaway key generated per page
// load; the wake tag in the menu button URL is the credential, the key
// only exists because relays reject unsigned events. Checked against
// BIP-340 test vector 0 in ceraa-wake-splash.test.mjs.

(function (global) {
  "use strict";

  // ---- SHA-256 (sync, small inputs only) ----
  var K = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
  ];
  function sha256(bytes) {
    var h = [0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19];
    var len = bytes.length;
    var padded = new Uint8Array((((len + 9 + 63) >> 6) << 6));
    padded.set(bytes);
    padded[len] = 0x80;
    var view = new DataView(padded.buffer);
    view.setUint32(padded.length - 4, (len << 3) >>> 0);
    view.setUint32(padded.length - 8, Math.floor(len / 0x20000000));
    var w = new Uint32Array(64);
    function rotr(x, n) { return (x >>> n) | (x << (32 - n)); }
    for (var block = 0; block < padded.length; block += 64) {
      var i;
      for (i = 0; i < 16; i++) w[i] = view.getUint32(block + i * 4);
      for (i = 16; i < 64; i++) {
        var s0 = rotr(w[i - 15], 7) ^ rotr(w[i - 15], 18) ^ (w[i - 15] >>> 3);
        var s1 = rotr(w[i - 2], 17) ^ rotr(w[i - 2], 19) ^ (w[i - 2] >>> 10);
        w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
      }
      var a = h[0], b = h[1], c = h[2], d = h[3], e = h[4], f = h[5], g = h[6], hh = h[7];
      for (i = 0; i < 64; i++) {
        var S1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25);
        var ch = (e & f) ^ (~e & g);
        var t1 = (hh + S1 + ch + K[i] + w[i]) >>> 0;
        var S0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22);
        var maj = (a & b) ^ (a & c) ^ (b & c);
        var t2 = (S0 + maj) >>> 0;
        hh = g; g = f; f = e; e = (d + t1) >>> 0; d = c; c = b; b = a; a = (t1 + t2) >>> 0;
      }
      h[0] = (h[0] + a) >>> 0; h[1] = (h[1] + b) >>> 0; h[2] = (h[2] + c) >>> 0; h[3] = (h[3] + d) >>> 0;
      h[4] = (h[4] + e) >>> 0; h[5] = (h[5] + f) >>> 0; h[6] = (h[6] + g) >>> 0; h[7] = (h[7] + hh) >>> 0;
    }
    var out = new Uint8Array(32);
    var ov = new DataView(out.buffer);
    for (var j = 0; j < 8; j++) ov.setUint32(j * 4, h[j]);
    return out;
  }

  // ---- secp256k1 in Jacobian coordinates ----
  var P = BigInt("0xfffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f");
  var N = BigInt("0xfffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141");
  var GX = BigInt("0x79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798");
  var GY = BigInt("0x483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8");
  var ZERO = [0n, 1n, 0n]; // point at infinity, Z = 0

  function mod(a) { var r = a % P; return r < 0n ? r + P : r; }
  function modPow(base, exp) {
    var result = 1n, b = mod(base), e = exp;
    while (e > 0n) {
      if (e & 1n) result = (result * b) % P;
      b = (b * b) % P;
      e >>= 1n;
    }
    return result;
  }
  function pointDouble(pt) {
    var X = pt[0], Y = pt[1], Z = pt[2];
    if (Z === 0n || Y === 0n) return ZERO;
    var Y2 = mod(Y * Y);
    var S = mod(4n * X * Y2);
    var M = mod(3n * X * X);
    var X3 = mod(M * M - 2n * S);
    var Y3 = mod(M * (S - X3) - 8n * Y2 * Y2);
    var Z3 = mod(2n * Y * Z);
    return [X3, Y3, Z3];
  }
  function pointAdd(p1, p2) {
    if (p1[2] === 0n) return p2;
    if (p2[2] === 0n) return p1;
    var Z1Z1 = mod(p1[2] * p1[2]), Z2Z2 = mod(p2[2] * p2[2]);
    var U1 = mod(p1[0] * Z2Z2), U2 = mod(p2[0] * Z1Z1);
    var S1 = mod(p1[1] * p2[2] * Z2Z2), S2 = mod(p2[1] * p1[2] * Z1Z1);
    if (U1 === U2) {
      if (S1 !== S2) return ZERO;
      return pointDouble(p1);
    }
    var H = mod(U2 - U1);
    var R = mod(S2 - S1);
    var H2 = mod(H * H), H3 = mod(H * H2);
    var X3 = mod(R * R - H3 - 2n * U1 * H2);
    var Y3 = mod(R * (U1 * H2 - X3) - S1 * H3);
    var Z3 = mod(H * p1[2] * p2[2]);
    return [X3, Y3, Z3];
  }
  function pointMul(k, pt) {
    var result = ZERO, addend = pt || [GX, GY, 1n];
    var scalar = k;
    while (scalar > 0n) {
      if (scalar & 1n) result = pointAdd(result, addend);
      addend = pointDouble(addend);
      scalar >>= 1n;
    }
    return result;
  }
  function toAffine(pt) {
    if (pt[2] === 0n) return null;
    var zInv = modPow(pt[2], P - 2n);
    var zInv2 = mod(zInv * zInv);
    return [mod(pt[0] * zInv2), mod(pt[1] * zInv2 * zInv)];
  }

  // ---- byte helpers ----
  function bytesToHex(bytes) {
    var s = "";
    for (var i = 0; i < bytes.length; i++) s += bytes[i].toString(16).padStart(2, "0");
    return s;
  }
  function hexToBytes(hex) {
    var out = new Uint8Array(hex.length / 2);
    for (var i = 0; i < out.length; i++) out[i] = parseInt(hex.substr(i * 2, 2), 16);
    return out;
  }
  function bytesToBig(bytes) {
    var v = 0n;
    for (var i = 0; i < bytes.length; i++) v = (v << 8n) | BigInt(bytes[i]);
    return v;
  }
  function bigToBytes(v) {
    return hexToBytes(v.toString(16).padStart(64, "0"));
  }
  function concat() {
    var total = 0, i;
    for (i = 0; i < arguments.length; i++) total += arguments[i].length;
    var out = new Uint8Array(total), off = 0;
    for (i = 0; i < arguments.length; i++) { out.set(arguments[i], off); off += arguments[i].length; }
    return out;
  }
  function taggedHash(tag, msg) {
    var tagBytes = new TextEncoder().encode(tag);
    var tagHash = sha256(tagBytes);
    return sha256(concat(tagHash, tagHash, msg));
  }
  function randomBytes(n) {
    var out = new Uint8Array(n);
    (global.crypto || require("crypto").webcrypto).getRandomValues(out);
    return out;
  }

  // ---- BIP-340 ----
  function pubkeyFromSecret(secret) {
    var d = bytesToBig(secret);
    if (d === 0n || d >= N) throw new Error("invalid secret key");
    return bytesToHex(bigToBytes(toAffine(pointMul(d))[0]));
  }

  // secret, msg, aux are Uint8Array (32, any, 32). Returns 64-byte sig.
  function schnorrSign(secret, msg, aux) {
    var d0 = bytesToBig(secret);
    if (d0 === 0n || d0 >= N) throw new Error("invalid secret key");
    var Ppt = toAffine(pointMul(d0));
    var d = (Ppt[1] & 1n) === 0n ? d0 : N - d0;
    var pk = bigToBytes(Ppt[0]);
    var tBytes = bigToBytes(d);
    var auxHash = taggedHash("BIP0340/aux", aux);
    for (var i = 0; i < 32; i++) tBytes[i] ^= auxHash[i];
    var rand = taggedHash("BIP0340/nonce", concat(tBytes, pk, msg));
    var k0 = bytesToBig(rand) % N;
    if (k0 === 0n) throw new Error("nonce generation failed");
    var Rpt = toAffine(pointMul(k0));
    var k = (Rpt[1] & 1n) === 0n ? k0 : N - k0;
    var rx = bigToBytes(Rpt[0]);
    var e = bytesToBig(taggedHash("BIP0340/challenge", concat(rx, pk, msg))) % N;
    var sig = concat(rx, bigToBytes((k + e * d) % N));
    if (!schnorrVerify(pk, msg, sig)) throw new Error("signature self-check failed");
    return sig;
  }

  function liftX(x) {
    if (x >= P) return null;
    var y2 = mod(mod(x * x) * x + 7n);
    var y = modPow(y2, (P + 1n) / 4n);
    if (mod(y * y) !== y2) return null;
    if ((y & 1n) !== 0n) y = P - y;
    return [x, y, 1n];
  }

  function schnorrVerify(pk, msg, sig) {
    try {
      var Ppt = liftX(bytesToBig(pk));
      if (!Ppt) return false;
      var r = bytesToBig(sig.slice(0, 32));
      var s = bytesToBig(sig.slice(32, 64));
      if (r >= P || s >= N) return false;
      var e = bytesToBig(taggedHash("BIP0340/challenge", concat(sig.slice(0, 32), pk, msg))) % N;
      // R = s*G - e*P
      var R = pointAdd(pointMul(s), pointMul(N - e, Ppt));
      var affine = toAffine(R);
      return affine !== null && (affine[1] & 1n) === 0n && affine[0] === r;
    } catch (err) {
      return false;
    }
  }

  // Builds and signs one Nostr event with a throwaway key. Returns the
  // event object ready for ["EVENT", event] on a relay websocket.
  function signWakeEvent(tag, kind, createdAt) {
    var secret;
    do { secret = randomBytes(32); } while (bytesToBig(secret) === 0n || bytesToBig(secret) >= N);
    var pubkey = pubkeyFromSecret(secret);
    var tags = [["t", tag]];
    var content = "wake";
    var serialized = JSON.stringify([0, pubkey, createdAt, kind, tags, content]);
    var id = sha256(new TextEncoder().encode(serialized));
    var sig = schnorrSign(secret, id, randomBytes(32));
    return {
      id: bytesToHex(id),
      pubkey: pubkey,
      created_at: createdAt,
      kind: kind,
      tags: tags,
      content: content,
      sig: bytesToHex(sig),
    };
  }

  var api = {
    sha256: sha256,
    bytesToHex: bytesToHex,
    hexToBytes: hexToBytes,
    pubkeyFromSecret: pubkeyFromSecret,
    schnorrSign: schnorrSign,
    schnorrVerify: schnorrVerify,
    signWakeEvent: signWakeEvent,
  };
  global.CeraaNostr = api;
  if (typeof module !== "undefined" && module.exports) module.exports = api;
})(typeof window !== "undefined" ? window : globalThis);
