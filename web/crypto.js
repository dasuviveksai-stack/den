// All encryption happens in this file, using the browser's built-in WebCrypto.
// The server sees the room ID, public keys and ciphertext, but never the room
// code or any of the keys made from it.

const ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"; // Crockford Base32
const CODE_LENGTH = 26; // 130 bits
const VERSION = "den-v1";

const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8", { fatal: true });

export function toBase64(bytes) {
  let binary = "";
  for (const byte of new Uint8Array(bytes)) binary += String.fromCharCode(byte);
  return btoa(binary).replaceAll("+", "-").replaceAll("/", "_").replaceAll("=", "");
}

export function fromBase64(text) {
  if (typeof text !== "string" || !/^[A-Za-z0-9_-]*$/.test(text)) throw new Error("Invalid base64");
  const binary = atob(text.replaceAll("-", "+").replaceAll("_", "/"));
  return Uint8Array.from(binary, (char) => char.charCodeAt(0));
}

// JSON arrays keep the fields separate, so different values can't run together
// and produce the same bytes.
const context = (...parts) => encoder.encode(JSON.stringify([VERSION, ...parts]));

// Room codes

export function newCode() {
  // 256 divides evenly by 32, so every character is equally likely.
  const bytes = crypto.getRandomValues(new Uint8Array(CODE_LENGTH));
  return Array.from(bytes, (byte) => ALPHABET[byte & 31]).join("");
}

export function readCode(text) {
  const code = text
    .toUpperCase()
    .replace(/[\s-]/g, "")
    .replaceAll("O", "0")
    .replace(/[IL]/g, "1");
  const valid = code.length === CODE_LENGTH && [...code].every((char) => ALPHABET.includes(char));
  return valid ? code : null;
}

export const groupCode = (code) => code.match(/.{1,4}/g).join("-");

export async function openCode(code) {
  const base = await crypto.subtle.importKey("raw", encoder.encode(code), "HKDF", false, ["deriveBits"]);
  const derive = (purpose) =>
    crypto.subtle.deriveBits(
      { name: "HKDF", hash: "SHA-256", salt: context("code"), info: context(purpose) },
      base,
      256,
    );
  const [room, tag, hello, pairSalt] = await Promise.all(
    ["room-id", "host-tag", "hello", "pair-salt"].map(derive),
  );
  return {
    room: toBase64(room),
    tagKey: await crypto.subtle.importKey("raw", tag, { name: "HMAC", hash: "SHA-256" }, false, [
      "sign",
      "verify",
    ]),
    helloKey: await crypto.subtle.importKey("raw", hello, "AES-GCM", false, ["encrypt", "decrypt"]),
    pairSalt,
  };
}

// Joining a room

export async function newIdentity() {
  const keys = await crypto.subtle.generateKey({ name: "ECDH", namedCurve: "P-256" }, false, [
    "deriveBits",
  ]);
  return {
    privateKey: keys.privateKey,
    pub: toBase64(await crypto.subtle.exportKey("raw", keys.publicKey)),
  };
}

// The host tag shows that the host's public key came from someone who knows
// the room code.
export async function signHost(secrets, hostPub) {
  return toBase64(await crypto.subtle.sign("HMAC", secrets.tagKey, context("host", secrets.room, hostPub)));
}

export function checkHost(secrets, hostPub, tag) {
  return crypto.subtle.verify(
    "HMAC",
    secrets.tagKey,
    fromBase64(tag),
    context("host", secrets.room, hostPub),
  );
}

const helloContext = (secrets, hostPub, guestPub, challenge) =>
  context("hello", secrets.room, hostPub, guestPub, challenge);

export function sealHello(secrets, hostPub, guestPub, challenge, name) {
  return seal(secrets.helloKey, { name }, helloContext(secrets, hostPub, guestPub, challenge));
}

export function openHello(secrets, hostPub, guestPub, challenge, box) {
  return open(secrets.helloKey, box, helloContext(secrets, hostPub, guestPub, challenge));
}

// The key shared only by the host and one guest. It needs both their private
// key exchange and the room code.
export async function pairKey(secrets, identity, hostPub, guestPub) {
  const theirs = identity.pub === hostPub ? guestPub : hostPub;
  const publicKey = await crypto.subtle.importKey(
    "raw",
    fromBase64(theirs),
    { name: "ECDH", namedCurve: "P-256" },
    false,
    [],
  );
  const shared = await crypto.subtle.deriveBits({ name: "ECDH", public: publicKey }, identity.privateKey, 256);
  const base = await crypto.subtle.importKey("raw", shared, "HKDF", false, ["deriveKey"]);
  return crypto.subtle.deriveKey(
    {
      name: "HKDF",
      hash: "SHA-256",
      salt: secrets.pairSalt,
      info: context("pair", secrets.room, hostPub, guestPub),
    },
    base,
    { name: "AES-GCM", length: 256 },
    false,
    ["encrypt", "decrypt"],
  );
}

// 100 bits. An attacker in the middle could try keys for both sides, which
// halves the effective strength, so a short 4-6 digit number isn't enough.
export async function fingerprint(secrets, hostPub, guestPub) {
  const hash = new Uint8Array(
    await crypto.subtle.digest("SHA-256", context("fingerprint", secrets.room, hostPub, guestPub)),
  );
  return groupCode(Array.from(hash.slice(0, 20), (byte) => ALPHABET[byte & 31]).join(""));
}

const keyContext = (secrets, epoch, guestId) => context("room-key", secrets.room, epoch, guestId);

export function sealRoomKey(secrets, key, epoch, guestId, rawKey, names) {
  return seal(key, { key: toBase64(rawKey), names }, keyContext(secrets, epoch, guestId));
}

export async function openRoomKey(secrets, key, epoch, guestId, box) {
  const { key: rawKey, names } = await open(key, box, keyContext(secrets, epoch, guestId));
  return { rawKey: fromBase64(rawKey), names };
}

export const newRoomKey = () => crypto.getRandomValues(new Uint8Array(32));

// Room messages

// Keyring holds only the current room key. Installing a new one drops the old
// one, so messages from an earlier epoch can't be opened.
export class Keyring {
  #room;
  #self;
  #current = null;

  constructor(room, self) {
    this.#room = room;
    this.#self = self;
  }

  get epoch() {
    return this.#current?.epoch ?? 0;
  }

  async install(epoch, rawKey) {
    if (!Number.isSafeInteger(epoch) || epoch <= this.epoch) throw new Error("Old room key");
    if (rawKey.length !== 32) throw new Error("Invalid room key");
    const base = await crypto.subtle.importKey("raw", rawKey, "HKDF", false, ["deriveKey"]);
    this.#current = { epoch, base, senders: new Map(), sent: 0, seen: new Map() };
  }

  // Each sender has their own key, so two people can't reuse the same key and
  // IV pair.
  #senderKey(state, sender) {
    if (!state.senders.has(sender)) {
      const derived = crypto.subtle.deriveKey(
        {
          name: "HKDF",
          hash: "SHA-256",
          salt: context("messages", this.#room),
          info: context("sender", state.epoch, sender),
        },
        state.base,
        { name: "AES-GCM", length: 256 },
        false,
        ["encrypt", "decrypt"],
      );
      state.senders.set(sender, derived);
    }
    return state.senders.get(sender);
  }

  #context(message) {
    const { epoch, from, to, kind, seq } = message;
    return context("message", this.#room, epoch, from, to, kind, seq);
  }

  async seal(kind, to, payload) {
    const state = this.#current;
    if (!state) throw new Error("No room key");
    const header = { epoch: state.epoch, from: this.#self, to, kind, seq: ++state.sent };
    const box = await seal(await this.#senderKey(state, this.#self), payload, this.#context(header));
    return { epoch: header.epoch, seq: header.seq, box };
  }

  async open(message) {
    const state = this.#current;
    const { epoch, from, to, kind, seq, box } = message;
    if (!state || epoch !== state.epoch) throw new Error("Wrong room key");
    if (from === this.#self) throw new Error("Own message sent back");
    const addressed = (kind === "chat" && to === "") || (kind === "signal" && to === this.#self);
    if (!addressed) throw new Error("Message for someone else");

    const isReplay = () => !Number.isSafeInteger(seq) || seq <= (state.seen.get(from) ?? 0);
    if (isReplay()) throw new Error("Repeated message");
    const payload = await open(await this.#senderKey(state, from), box, this.#context(message));
    // Check again, in case another copy was opened at the same time.
    if (isReplay()) throw new Error("Repeated message");
    state.seen.set(from, seq);
    return payload;
  }
}

// AES-GCM

async function seal(key, value, additionalData) {
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const data = await crypto.subtle.encrypt(
    { name: "AES-GCM", iv, additionalData },
    key,
    encoder.encode(JSON.stringify(value)),
  );
  return { iv: toBase64(iv), data: toBase64(data) };
}

async function open(key, box, additionalData) {
  const iv = fromBase64(box.iv);
  if (iv.length !== 12) throw new Error("Invalid IV");
  const data = await crypto.subtle.decrypt(
    { name: "AES-GCM", iv, additionalData },
    key,
    fromBase64(box.data),
  );
  return JSON.parse(decoder.decode(data));
}
