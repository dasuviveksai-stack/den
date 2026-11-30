import { Call } from "./call.js";
import { groupCode, newCode, readCode } from "./crypto.js";
import { MAX_TEXT, Room, cleanName } from "./net.js";

const $ = (id) => document.getElementById(id);

const MAX_LOG = 1000;

const CLOSED = {
  left: "",
  disconnected: "The connection to the room was lost.",
  failed: "Something went wrong, so Den left the room. You can try again.",
  untrusted: "This room couldn't prove it knows your code, so Den didn't join. Ask your friend for a new code.",
  busy: "Den can't take this request right now. Wait a minute and try again.",
  "not-found": "There's no open room with that code. Check the code and make sure the host is still there.",
  "room-full": "That room is full.",
  declined: "The host didn't let you in.",
  "no-answer": "The host didn't answer in time. You can ask again.",
  removed: "The host removed you from the room.",
  "host-left": "The host left, so the room closed.",
  expired: "Your connection or room reached its time limit and closed.",
};

const CONNECTION = {
  new: "connecting",
  connecting: "connecting",
  disconnected: "reconnecting",
  failed: "couldn't connect",
};

let room = null;
let call = null;
let code = "";
let knownNames = new Map();
const tiles = new Map(); // member ID -> call tile

function element(tag, text, className) {
  const node = document.createElement(tag);
  if (text) node.textContent = text;
  if (className) node.className = className;
  return node;
}

function button(text, label, onClick, className) {
  const node = element("button", text, className);
  node.type = "button";
  node.setAttribute("aria-label", label);
  node.addEventListener("click", onClick);
  return node;
}

function showPage(id) {
  for (const page of ["start", "waiting", "room"]) $(page).hidden = page !== id;
}

function showNotice(id, text) {
  $(id).textContent = text;
  $(id).hidden = !text;
}

// Joining and leaving

function enter(roomCode, isHost) {
  const name = cleanName($("name").value);
  if (!name) {
    showNotice("notice", "Enter a name so your friends know who you are.");
    $("name").focus();
    return;
  }
  if (!window.isSecureContext || !navigator.mediaDevices || !crypto.subtle) {
    showNotice("notice", "Den needs a secure connection. Open the exact https:// address you were given.");
    return;
  }

  code = roomCode;
  showNotice("notice", "");
  $("waiting-title").textContent = isHost ? "Opening your room…" : "Connecting…";
  $("check").hidden = true;
  showPage("waiting");
  $("waiting-title").focus();

  const current = new Room({
    code,
    name,
    isHost,
    on: {
      waiting(characters) {
        $("waiting-title").textContent = "Waiting for the host to let you in";
        $("check-code").textContent = characters;
        $("check").hidden = false;
      },
      entered: openRoomPage,
      changed: render,
      chat: ({ from, text }) => addMessage(from, text),
      signal: (from, message) => call.receive(from, message),
      call: (legs) => call.setLegs(legs),
      turn: (access) => call.setAccess(access),
      callFull: () => call.full(),
      warning: (text) => showNotice("warning", text),
      closed: closeRoomPage,
    },
  });
  room = current;
  call = new Call(current, {
    changed: render,
    warning: (text) => showNotice("warning", text),
  });
  current.start().catch(() => {
    if (room === current) current.leave();
    showNotice("notice", CLOSED.failed);
  });
}

function openRoomPage() {
  $("code").value = "";
  $("check-code").textContent = "";
  $("code-section").hidden = !room.isHost;
  $("room-code").textContent = room.isHost ? groupCode(code) : "";
  if (!room.isHost) code = "";
  showPage("room");
  // On phones, open the people list so the host can see the room code.
  setPeopleOpen(room.isHost);
  $("text").focus();
}

function closeRoomPage(reason) {
  const ended = call;
  room = call = null;
  ended?.stop();
  code = "";
  knownNames = new Map();
  for (const id of [...tiles.keys()]) removeTile(id);
  for (const id of ["log", "members", "requests"]) $(id).replaceChildren();
  for (const id of ["room-code", "check-code", "status"]) $(id).textContent = "";
  for (const id of ["text", "code"]) $(id).value = "";
  showNotice("warning", "");
  setPeopleOpen(false);
  document.title = "Den";
  showPage("start");
  showNotice("notice", CLOSED[reason] ?? CLOSED.failed);
  $("name").focus();
}

function setPeopleOpen(open) {
  $("people").classList.toggle("open", open);
  $("people-toggle").setAttribute("aria-expanded", String(open));
}

// Messages

function addLine(...content) {
  const log = $("log");
  const atBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 60;
  const now = new Date();
  const time = element("time", now.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }));
  time.dateTime = now.toISOString();
  const line = element("li");
  line.append(time, ...content);
  log.append(line);
  while (log.children.length > MAX_LOG) log.firstElementChild.remove();
  // Don't pull people back down while they're reading older messages.
  if (atBottom) log.scrollTop = log.scrollHeight;
  return line;
}

function addMessage(from, text) {
  const mine = from === room.id;
  const line = addLine(element("b", room.names.get(from)), element("p", text));
  if (mine) {
    line.className = "mine";
    $("log").scrollTop = $("log").scrollHeight;
  }
}

function noteArrivals() {
  // Names only change when the host sends a new key.
  if (!room.ready) return;
  if (knownNames.size > 0) {
    for (const [id, name] of room.names) {
      if (!knownNames.has(id)) addLine(element("p", `${name} joined.`)).className = "event";
    }
    for (const [id, name] of knownNames) {
      if (!room.names.has(id)) addLine(element("p", `${name} left.`)).className = "event";
    }
  }
  knownNames = new Map(room.names);
}

// Room display

let requestsShown = "";
let membersShown = "";

function render() {
  if (!room || !call || $("room").hidden) return;
  noteArrivals();
  renderRequests();
  renderMembers();
  renderCall();
  $("status").textContent = room.ready ? "" : "Updating the room's keys…";
}

// Redraw a list only when it changes, so keyboard focus isn't lost.
function renderRequests() {
  const list = [...room.requests].map(([id, { name, fingerprint }]) => ({ id, name, fingerprint }));
  const shown = JSON.stringify(list);
  if (shown === requestsShown && $("requests").children.length === list.length) return;
  requestsShown = shown;

  $("requests").replaceChildren(
    ...list.map(({ id, name, fingerprint }) => {
      const item = element("li");
      item.append(
        element("b", name),
        element("p", fingerprint, "mono"),
        button("Let in", `Let ${name} in`, () => room.admit(id), "let-in"),
        button("Decline", `Decline ${name}`, () => room.decline(id)),
      );
      return item;
    }),
  );
  $("requests-section").hidden = list.length === 0;
  $("people-toggle").textContent = list.length ? `People (${list.length} waiting)` : "People";
  document.title = list.length ? `(${list.length}) Den` : "Den";
}

function renderMembers() {
  const list = [...room.names].map(([id, name]) => ({ id, name, inCall: call.legs.has(id) }));
  const shown = JSON.stringify(list);
  if (shown === membersShown && $("members").children.length === list.length) return;
  membersShown = shown;

  $("members").replaceChildren(
    ...list.map(({ id, name, inCall }) => {
      const item = element("li");
      const label = element("span", name);
      const notes = [id === room.id && "you", inCall && "in call"].filter(Boolean).join(", ");
      if (notes) label.append(" ", element("small", `(${notes})`));
      item.append(label);
      if (room.isHost && id !== room.id) {
        const remove = () => {
          if (confirm(`Remove ${name} from the room?`)) room?.remove(id);
        };
        item.append(button("Remove", `Remove ${name}`, remove, "danger"));
      }
      return item;
    }),
  );
}

function renderCall() {
  const callers = call.legs.size;
  $("call-join").hidden = call.active;
  $("call-join").disabled = call.joining;
  $("call-join").textContent = call.joining ? "Joining…" : callers ? `Join call (${callers})` : "Start call";
  $("call").hidden = !call.active;
  $("mute").textContent = call.muted ? "Unmute" : "Mute";
  $("mute").setAttribute("aria-pressed", String(call.muted));
  $("camera").textContent = call.cameraOn ? "Turn camera off" : "Turn camera on";
  $("camera").setAttribute("aria-pressed", String(call.cameraOn));

  const people = new Map();
  if (call.active) {
    people.set(room.id, {
      stream: call.local,
      camera: call.cameraOn,
      note: call.muted ? "muted" : "",
    });
    for (const [id, peer] of call.peers) {
      const note = CONNECTION[peer.state] ?? (peer.muted ? "muted" : "");
      people.set(id, { stream: peer.stream, camera: peer.camera, note });
    }
  }
  for (const id of [...tiles.keys()]) if (!people.has(id)) removeTile(id);
  for (const [id, person] of people) renderTile(id, person);
}

function renderTile(id, { stream, camera, note }) {
  let tile = tiles.get(id);
  if (!tile) {
    const root = element("div");
    const video = element("video");
    const label = element("p");
    video.autoplay = true;
    video.playsInline = true;
    video.muted = id === room.id; // don't play our own voice back
    root.append(video, label);
    $("tiles").append(root);
    tile = { root, video, label };
    tiles.set(id, tile);
  }
  if (tile.video.srcObject !== stream) {
    tile.video.srcObject = stream;
    tile.video.play().catch((error) => {
      if (error.name === "NotAllowedError") {
        showNotice("warning", "Your browser blocked the call's sound. Click or tap the call to turn it on.");
      }
    });
  }
  const name = id === room.id ? "You" : (room.names.get(id) ?? "Someone");
  tile.label.textContent = note ? `${name} (${note})` : name;
  tile.root.className = ["tile", id === room.id && "self", !camera && "no-camera"].filter(Boolean).join(" ");
}

function removeTile(id) {
  const tile = tiles.get(id);
  tiles.delete(id);
  if (!tile) return;
  tile.video.srcObject = null;
  tile.root.remove();
}

// Page controls

$("create").addEventListener("click", () => enter(newCode(), true));

$("join-form").addEventListener("submit", (event) => {
  event.preventDefault();
  const entered = readCode($("code").value);
  if (entered) {
    enter(entered, false);
  } else {
    showNotice("notice", "That code isn't complete. Room codes have 26 letters and numbers.");
    $("code").focus();
  }
});

$("cancel").addEventListener("click", () => room?.leave());

$("leave").addEventListener("click", () => {
  const question = room?.isHost
    ? "Leave and close the room for everyone?"
    : "Leave the room? Its messages will disappear from this page.";
  if (confirm(question)) room?.leave();
});

$("people-toggle").addEventListener("click", () => {
  setPeopleOpen(!$("people").classList.contains("open"));
});

$("copy").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText(groupCode(code));
    $("copy").textContent = "Copied";
  } catch {
    $("copy").textContent = "Select the code above to copy it";
  }
  setTimeout(() => ($("copy").textContent = "Copy code"), 2500);
});

function sendMessage() {
  const text = $("text").value.trim();
  if (!room || !text || text.length > MAX_TEXT) return;
  showNotice("warning", "");
  room.sendChat(text);
  $("text").value = "";
}

$("chat-form").addEventListener("submit", (event) => {
  event.preventDefault();
  sendMessage();
});

$("text").addEventListener("keydown", (event) => {
  // Enter also confirms a word in some keyboards, such as Japanese. Don't send
  // the message then.
  if (event.key !== "Enter" || event.shiftKey || event.isComposing) return;
  event.preventDefault();
  sendMessage();
});

$("call-join").addEventListener("click", () => {
  showNotice("warning", "");
  call?.join();
});
$("call-leave").addEventListener("click", () => {
  call?.leave();
  $("call-join").focus();
});
$("mute").addEventListener("click", () => call?.toggleMute());
$("camera").addEventListener("click", () => call?.toggleCamera());
$("tiles").addEventListener("click", () => {
  for (const { video } of tiles.values()) video.play().catch(() => {});
});

window.addEventListener("beforeunload", (event) => {
  if (!room || $("room").hidden) return;
  event.preventDefault();
  event.returnValue = ""; // some browsers still need this to show the warning
});

// If the browser restores this page with Back, don't bring the old room back.
window.addEventListener("pagehide", () => room?.leave());
