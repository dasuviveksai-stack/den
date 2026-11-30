// To run these, start `python3 -m http.server 8090 --bind 127.0.0.1` in the web
// folder, then open http://localhost:8090/crypto.test.html
import * as c from "./crypto.js";
import { cleanName } from "./net.js";

const tests = [];
const test = (name, run) => tests.push({ name, run });

function equal(actual, expected) {
  const [a, b] = [JSON.stringify(actual), JSON.stringify(expected)];
  if (a !== b) throw new Error(`expected ${b}, got ${a}`);
}

async function rejects(promise) {
  let value;
  try {
    value = await promise;
  } catch {
    return;
  }
  throw new Error(`should have failed, but returned ${JSON.stringify(value)}`);
}

const flip = (text) => (text[0] === "A" ? "B" : "A") + text.slice(1);

async function pair() {
  const secrets = await c.openCode(c.newCode());
  const host = await c.newIdentity();
  const guest = await c.newIdentity();
  const keys = await Promise.all([
    c.pairKey(secrets, host, host.pub, guest.pub),
    c.pairKey(secrets, guest, host.pub, guest.pub),
  ]);
  return { secrets, host, guest, hostKey: keys[0], guestKey: keys[1] };
}

async function rings(epoch = 1) {
  const raw = c.newRoomKey();
  const [ann, ben, cat] = ["ann", "ben", "cat"].map((id) => new c.Keyring("room", id));
  for (const ring of [ann, ben, cat]) await ring.install(epoch, raw);
  return { ann, ben, cat };
}

async function message(ring, from, kind, to, payload) {
  return { from, to, kind, ...(await ring.seal(kind, to, payload)) };
}

test("codes have 26 characters and don't repeat", () => {
  const codes = new Set(Array.from({ length: 500 }, c.newCode));
  equal(codes.size, 500);
  for (const code of codes) equal(/^[0-9A-HJKMNP-TV-Z]{26}$/.test(code), true);
});

test("codes can be typed with spaces, dashes, lowercase and lookalikes", () => {
  const code = c.newCode();
  equal(c.readCode(` ${c.groupCode(code).toLowerCase()} `), code);
  equal(c.readCode("OIL" + "A".repeat(23)), "011" + "A".repeat(23));
  equal(c.readCode("A".repeat(25)), null);
  equal(c.readCode("U".repeat(26)), null);
});

test("base64 handles every length and rejects bad input", async () => {
  for (let n = 0; n < 70; n++) {
    const bytes = crypto.getRandomValues(new Uint8Array(n));
    equal([...c.fromBase64(c.toBase64(bytes))], [...bytes]);
  }
  await rejects((async () => c.fromBase64("a+b/"))());
});

test("the same code opens the same room, and other codes don't", async () => {
  const code = c.newCode();
  equal((await c.openCode(code)).room, (await c.openCode(code)).room);
  equal((await c.openCode(code)).room === (await c.openCode(c.newCode())).room, false);
  equal((await c.openCode(code)).room.length, 43);
});

test("host keys need the right room code and can't be swapped", async () => {
  const { secrets, host, guest } = await pair();
  const tag = await c.signHost(secrets, host.pub);
  equal(tag.length, 43);
  equal(host.pub.length, 87);
  equal(await c.checkHost(secrets, host.pub, tag), true);
  equal(await c.checkHost(secrets, guest.pub, tag), false);
  equal(await c.checkHost(await c.openCode(c.newCode()), host.pub, tag), false);
});

test("join requests only work with the same code, keys and challenge", async () => {
  const { secrets, host, guest } = await pair();
  const box = await c.sealHello(secrets, host.pub, guest.pub, "one", "Sam");
  equal(await c.openHello(secrets, host.pub, guest.pub, "one", box), { name: "Sam" });
  await rejects(c.openHello(secrets, host.pub, guest.pub, "two", box));
  await rejects(c.openHello(secrets, host.pub, host.pub, "one", box));
  await rejects(c.openHello(secrets, guest.pub, guest.pub, "one", box));
  const wrong = { ...secrets, helloKey: (await c.openCode(c.newCode())).helloKey };
  await rejects(c.openHello(wrong, host.pub, guest.pub, "one", box));
});

test("fingerprints match, and change if either key changes", async () => {
  const { secrets, host, guest } = await pair();
  const other = await c.newIdentity();
  const shown = await c.fingerprint(secrets, host.pub, guest.pub);
  equal(/^([0-9A-Z]{4}-){4}[0-9A-Z]{4}$/.test(shown), true);
  equal(await c.fingerprint(secrets, host.pub, guest.pub), shown);
  equal((await c.fingerprint(secrets, host.pub, other.pub)) === shown, false);
  equal((await c.fingerprint(secrets, other.pub, guest.pub)) === shown, false);
});

test("room keys open only for the right guest and epoch", async () => {
  const { secrets, host, guest, hostKey, guestKey } = await pair();
  const raw = c.newRoomKey();
  const names = { a: "Ann", b: "Ben" };
  const box = await c.sealRoomKey(secrets, hostKey, 3, "b", raw, names);
  const opened = await c.openRoomKey(secrets, guestKey, 3, "b", box);
  equal([...opened.rawKey], [...raw]);
  equal(opened.names, names);
  await rejects(c.openRoomKey(secrets, guestKey, 4, "b", box));
  await rejects(c.openRoomKey(secrets, guestKey, 3, "c", box));
  await rejects(c.openRoomKey(secrets, guestKey, 3, "b", { ...box, data: flip(box.data) }));

  const stranger = await c.newIdentity();
  const strangerKey = await c.pairKey(secrets, stranger, host.pub, stranger.pub);
  await rejects(c.openRoomKey(secrets, strangerKey, 3, "b", box));

  // Having the right key pair isn't enough without the room code.
  const otherCode = await c.openCode(c.newCode());
  const mixed = { ...secrets, pairSalt: otherCode.pairSalt };
  const wrongCodeKey = await c.pairKey(mixed, guest, host.pub, guest.pub);
  await rejects(c.openRoomKey(secrets, wrongCodeKey, 3, "b", box));
});

test("invalid public keys are rejected", async () => {
  const { secrets, host } = await pair();
  const bad = c.toBase64(new Uint8Array(65).fill(4));
  await rejects(c.pairKey(secrets, host, host.pub, bad));
});

test("everyone in the room can read a chat message", async () => {
  const { ann, ben, cat } = await rings();
  const sent = await message(ann, "ann", "chat", "", { text: "hi 👋" });
  equal(await ben.open(sent), { text: "hi 👋" });
  equal(await cat.open(sent), { text: "hi 👋" });
});

test("changing any part of a message makes it unreadable", async () => {
  const { ann, ben } = await rings();
  const sent = await message(ann, "ann", "chat", "", { text: "hi" });
  const changes = [
    { from: "cat" },
    { to: "ben", kind: "signal" },
    { seq: sent.seq + 1 },
    { epoch: 2 },
    { box: { ...sent.box, data: flip(sent.box.data) } },
    { box: { ...sent.box, iv: flip(sent.box.iv) } },
  ];
  for (const change of changes) await rejects(ben.open({ ...sent, ...change }));
  equal(await ben.open(sent), { text: "hi" });
});

test("repeated, old and reflected messages are rejected", async () => {
  const { ann, ben } = await rings();
  const first = await message(ann, "ann", "chat", "", { text: "1" });
  const second = await message(ann, "ann", "chat", "", { text: "2" });
  const copies = await Promise.allSettled([ben.open(second), ben.open(second)]);
  equal(copies.filter((copy) => copy.status === "fulfilled").length, 1);
  await rejects(ben.open(second));
  await rejects(ben.open(first));
  await rejects(ann.open(first));
});

test("call setup opens only for the person it was sent to", async () => {
  const { ann, ben, cat } = await rings();
  const sent = await message(ann, "ann", "signal", "ben", { sdp: "x" });
  await rejects(cat.open(sent));
  await rejects(cat.open({ ...sent, to: "cat" }));
  equal(await ben.open(sent), { sdp: "x" });
});

test("someone who was removed can't read new messages", async () => {
  const { ann, ben, cat } = await rings();
  const raw = c.newRoomKey();
  const old = await message(ann, "ann", "chat", "", { text: "old" });
  await ann.install(2, raw);
  await ben.install(2, raw);
  const sent = await message(ann, "ann", "chat", "", { text: "new" });
  await rejects(cat.open(sent));
  await rejects(cat.open({ ...sent, epoch: 1 }));
  await rejects(ben.open(old));
  equal(await ben.open(sent), { text: "new" });
});

test("room keys can't be reused or rolled back", async () => {
  const { ann } = await rings(5);
  await rejects(ann.install(5, c.newRoomKey()));
  await rejects(ann.install(4, c.newRoomKey()));
  await rejects(ann.install(6, new Uint8Array(16)));
  await ann.install(6, c.newRoomKey());
});

test("names lose hidden characters and extra length", () => {
  equal(cleanName("  Sam‮ \n​ Lee "), "Sam Lee");
  equal(cleanName("​⁦"), "");
  equal([...cleanName("👋".repeat(40))].length, 24);
  equal(cleanName({}), "");
});

const lines = [];
let failed = 0;
for (const { name, run } of tests) {
  try {
    await run();
    lines.push(`ok    ${name}`);
  } catch (error) {
    failed++;
    lines.push(`FAIL  ${name}: ${error.message}`);
  }
}
lines.push("", `${tests.length - failed} of ${tests.length} passed`);
document.getElementById("results").textContent = lines.join("\n");
document.title = failed ? "FAILED" : "PASSED";
