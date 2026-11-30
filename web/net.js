import {
  Keyring,
  checkHost,
  fingerprint,
  newIdentity,
  newRoomKey,
  openCode,
  openHello,
  openRoomKey,
  pairKey,
  sealHello,
  sealRoomKey,
  signHost,
} from "./crypto.js";

export const MAX_TEXT = 4000;
export const MAX_NAME = 24;

// Remove control characters and invisible text-direction marks, which can make
// one name look like another.
export function cleanName(value) {
  if (typeof value !== "string") return "";
  const visible = value.replace(/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/gu, "").replace(/\s+/g, " ").trim();
  return [...visible].slice(0, MAX_NAME).join("").trim();
}

// Room handles the connection, joining and keys for one room. It passes changes
// to the page through the `on` callbacks:
//   entered, waiting, changed, chat, signal, call, turn, callFull, warning, closed
export class Room {
  id = null;
  ready = false;
  names = new Map(); // member ID -> name, chosen by the host
  requests = new Map(); // host only: people waiting

  #code;
  #name;
  #on;
  #socket;
  #secrets;
  #identity;
  #hostPub;
  #pair; // guest only: key shared with the host
  #guests = new Map(); // host only: ID -> { name, key } for approved guests
  #listed = new Set(); // host only: guests who have been in a member list
  #keyring;
  #entered = false;
  #closed = false;

  #inbox = Promise.resolve();
  #outbox = Promise.resolve();
  #held = []; // messages waiting for a room key
  #unconfirmed = new Map();
  #lastRef = 0;

  constructor({ code, name, isHost, on }) {
    this.#code = code;
    this.#name = name;
    this.isHost = isHost;
    this.#on = on;
  }

  async start() {
    this.#secrets = await openCode(this.#code);
    this.#identity = await newIdentity();
    if (this.#closed) return;

    const url = new URL("/ws", location.href);
    url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
    this.#socket = new WebSocket(url);
    this.#socket.onopen = () => this.#begin().catch(() => this.#finish("failed"));
    this.#socket.onclose = () => {
      // Handle any final message first, since it may say why we were closed.
      this.#inbox = this.#inbox.then(() => this.#finish("disconnected"));
    };
    this.#socket.onmessage = (event) => {
      // Handle messages in order. A new key must be ready before the messages
      // that use it.
      this.#inbox = this.#inbox
        .then(() => (this.#closed ? undefined : this.#receive(JSON.parse(event.data))))
        .catch(() => this.#finish("failed"));
    };
  }

  leave() {
    this.#finish("left");
  }

  async #begin() {
    const { room } = this.#secrets;
    if (!this.isHost) return this.#transmit({ type: "find", room });
    this.#hostPub = this.#identity.pub;
    const tag = await signHost(this.#secrets, this.#hostPub);
    this.#transmit({ type: "create", room, pub: this.#hostPub, tag });
  }

  #transmit(message) {
    if (this.#socket?.readyState === WebSocket.OPEN) this.#socket.send(JSON.stringify(message));
  }

  #finish(reason) {
    if (this.#closed) return;
    this.#closed = true;
    this.ready = false;
    this.#socket?.close();
    // Drop our references to keys and unsent text. Browsers don't let pages
    // securely erase memory.
    this.#keyring = this.#secrets = this.#identity = this.#pair = this.#code = null;
    this.#guests.clear();
    this.#unconfirmed.clear();
    this.#held = [];
    this.requests.clear();
    this.names.clear();
    this.#on.closed(reason);
  }

  async #receive(message) {
    switch (message.type) {
      case "created":
        this.id = message.id;
        this.#keyring = new Keyring(this.#secrets.room, this.id);
        return;
      case "found":
        return this.#knock(message);
      case "waiting":
        return this.#on.waiting(await fingerprint(this.#secrets, this.#hostPub, this.#identity.pub));
      case "request":
        return this.#addRequest(message);
      case "request-gone":
        this.requests.delete(message.id);
        // They left before our approval reached the server.
        this.#guests.delete(message.id);
        return this.#on.changed();
      case "roster":
        this.ready = false;
        if (this.isHost) await this.#makeKeys(message);
        return this.#on.changed();
      case "rekeyed":
        if (this.isHost && message.epoch === this.#keyring.epoch) this.#becomeReady();
        return;
      case "key":
        return this.#acceptKey(message);
      case "msg":
        return this.#openMessage(message);
      case "ok":
        return this.#confirm(message.ref);
      case "stale":
        return this.#retry(message.ref);
      case "call":
        return this.#on.call(message.legs);
      case "turn":
        return this.#on.turn(message.access);
      case "call-full":
        return this.#on.callFull();
      case "closed":
        return this.#finish(message.reason);
    }
  }

  // Joining

  async #knock({ id, pub, tag, challenge }) {
    if (this.isHost || this.#hostPub) throw new Error("Unexpected reply");
    if (!(await checkHost(this.#secrets, pub, tag))) return this.#finish("untrusted");
    this.id = id;
    this.#hostPub = pub;
    this.#pair = await pairKey(this.#secrets, this.#identity, pub, this.#identity.pub);
    this.#keyring = new Keyring(this.#secrets.room, id);
    const hello = await sealHello(this.#secrets, pub, this.#identity.pub, challenge, this.#name);
    this.#transmit({ type: "knock", pub: this.#identity.pub, hello });
  }

  async #addRequest({ id, pub, hello, challenge }) {
    if (!this.isHost) return;
    try {
      const opened = await openHello(this.#secrets, this.#hostPub, pub, challenge, hello);
      const name = cleanName(opened.name);
      if (!name) throw new Error("Missing name");
      this.requests.set(id, {
        name: this.#unusedName(name),
        key: await pairKey(this.#secrets, this.#identity, this.#hostPub, pub),
        fingerprint: await fingerprint(this.#secrets, this.#hostPub, pub),
      });
      this.#on.changed();
    } catch {
      // They don't have the room code, or their request was changed.
      this.#transmit({ type: "decline", id });
    }
  }

  #unusedName(name) {
    const taken = new Set([this.#name, ...[...this.#guests.values()].map((guest) => guest.name)]);
    for (const request of this.requests.values()) taken.add(request.name);
    const lower = new Set([...taken].map((used) => used.toLowerCase()));
    if (!lower.has(name.toLowerCase())) return name;
    let number = 2;
    while (lower.has(`${name} (${number})`.toLowerCase())) number++;
    return `${name} (${number})`;
  }

  admit(id) {
    const request = this.requests.get(id);
    if (!request) return;
    this.requests.delete(id);
    this.#guests.set(id, request);
    this.#transmit({ type: "admit", id });
    this.#on.changed();
  }

  decline(id) {
    this.requests.delete(id);
    this.#transmit({ type: "decline", id });
    this.#on.changed();
  }

  remove(id) {
    // Forget their key now so they can't be sent another room key.
    this.#guests.delete(id);
    this.ready = false;
    this.#transmit({ type: "remove", id });
    this.#on.changed();
  }

  // Room keys

  async #makeKeys({ epoch, members }) {
    if (epoch <= this.#keyring.epoch) throw new Error("Old member list");
    const guestIds = members.filter((id) => id !== this.id);

    // The server can't add someone: only guests this host approved have a key
    // here. Anyone else is removed.
    const strangers = guestIds.filter((id) => !this.#guests.has(id));
    if (strangers.length > 0) {
      for (const id of strangers) this.#transmit({ type: "remove", id });
      return;
    }
    for (const id of guestIds) this.#listed.add(id);
    for (const id of this.#guests.keys()) {
      // Someone approved a moment ago may not be listed yet. Anyone who was
      // listed before and isn't now has left, so forget their key.
      if (this.#listed.has(id) && !guestIds.includes(id)) this.#guests.delete(id);
    }

    const names = { [this.id]: this.#name };
    for (const id of guestIds) names[id] = this.#guests.get(id).name;

    const rawKey = newRoomKey();
    const keys = {};
    for (const id of guestIds) {
      const guest = this.#guests.get(id);
      // They may have been removed while the other keys were being made. The
      // removal will send a new member list.
      if (!guest) return;
      keys[id] = await sealRoomKey(this.#secrets, guest.key, epoch, id, rawKey, names);
    }
    if (this.#closed || guestIds.some((id) => !this.#guests.has(id))) return;

    await this.#keyring.install(epoch, rawKey);
    this.names = new Map(Object.entries(names));
    this.#transmit({ type: "rekey", epoch, keys });
  }

  async #acceptKey({ epoch, box }) {
    if (this.isHost) return;
    const { rawKey, names } = await openRoomKey(this.#secrets, this.#pair, epoch, this.id, box);
    await this.#keyring.install(epoch, rawKey);
    // Use the host's encrypted member list, not the server's.
    this.names = new Map(Object.entries(names).map(([id, name]) => [id, cleanName(name) || "Unnamed"]));
    this.#becomeReady();
  }

  #becomeReady() {
    this.ready = true;
    if (!this.#entered) {
      this.#entered = true;
      this.#on.entered();
    }
    this.#on.changed();
    const waiting = this.#held.sort((a, b) => a.ref - b.ref);
    this.#held = [];
    for (const item of waiting) this.#queue(item);
  }

  // Messages

  sendChat(text) {
    this.#queue({ ref: ++this.#lastRef, kind: "chat", to: "", payload: { text } });
  }

  sendSignal(to, payload) {
    this.#queue({ ref: ++this.#lastRef, kind: "signal", to, payload });
  }

  #queue(item) {
    // Encrypt one message at a time so they're sent in order.
    this.#outbox = this.#outbox
      .then(async () => {
        if (this.#closed) return;
        if (!this.ready) {
          this.#held.push(item);
          return;
        }
        this.#unconfirmed.set(item.ref, item);
        const sealed = await this.#keyring.seal(item.kind, item.to, item.payload);
        this.#transmit({ type: "send", ref: item.ref, to: item.to, kind: item.kind, ...sealed });
      })
      .catch(() => {
        if (!this.#closed) this.#on.warning("A message couldn't be sent.");
      });
  }

  #confirm(ref) {
    const item = this.#unconfirmed.get(ref);
    this.#unconfirmed.delete(ref);
    if (item?.kind === "chat") this.#on.chat({ from: this.id, text: item.payload.text });
  }

  // Someone joined or left while this message was on its way. Encrypt it again
  // with the new key, so someone who left can't read it.
  #retry(ref) {
    const item = this.#unconfirmed.get(ref);
    this.#unconfirmed.delete(ref);
    if (item) this.#queue(item);
  }

  async #openMessage(message) {
    let payload;
    try {
      if (!this.names.has(message.from)) throw new Error("Unknown sender");
      payload = await this.#keyring.open(message);
      const isText = typeof payload?.text === "string" && payload.text.length <= MAX_TEXT;
      if (message.kind === "chat" && !isText) throw new Error("Invalid message");
    } catch {
      this.#on.warning("A message couldn't be verified, so it isn't shown.");
      return;
    }
    if (message.kind === "chat") this.#on.chat({ from: message.from, text: payload.text });
    else this.#on.signal(message.from, payload);
  }

  // Calls

  joinCall() {
    this.#transmit({ type: "call-join" });
  }

  leaveCall() {
    this.#transmit({ type: "call-leave" });
  }

  refreshCall() {
    this.#transmit({ type: "call-refresh" });
  }
}
