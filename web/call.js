// Calls connect every pair of people, always through the relay on the host's
// Mac. For each pair, the person with the lower ID makes the offers, so both
// sides never make one at the same time.

const VIDEO = { width: { ideal: 640 }, height: { ideal: 360 }, frameRate: { ideal: 24, max: 24 } };
const MAX_BITRATE = { audio: 48_000, video: 400_000 };
const REFRESH_EVERY = 8 * 60 * 1000; // relay access lasts 10 minutes
const MAX_RESTARTS = 3;

const isRelay = (candidate) => / typ relay( |$)/.test(candidate);

// Relay-only mode should already hide other addresses. This also removes them
// in case a browser includes one anyway.
const hideAddress = (candidate) => candidate.replace(/ raddr \S+ rport \d+/, " raddr 0.0.0.0 rport 0");

function cleanDescription({ type, sdp }) {
  const lines = sdp
    .split("\r\n")
    .filter((line) => !line.startsWith("a=candidate:") || isRelay(line))
    .map((line) => (line.startsWith("a=candidate:") ? hideAddress(line) : line));
  return { type, sdp: lines.join("\r\n") };
}

export class Call {
  active = false;
  joining = false;
  muted = false;
  local = new MediaStream();
  peers = new Map(); // member ID -> peer
  legs = new Map(); // member ID -> call leg, for everyone in the call

  #room;
  #on;
  #access = null;
  #refreshTimer = null;
  #attempt = 0;
  #cameraBusy = false;

  // `on` has two callbacks: changed() and warning(text).
  constructor(room, on) {
    this.#room = room;
    this.#on = on;
  }

  get cameraOn() {
    return this.local.getVideoTracks().length > 0;
  }

  async join() {
    if (this.active || this.joining) return;
    this.joining = true;
    const attempt = ++this.#attempt;
    this.#on.changed();
    try {
      const media = await navigator.mediaDevices.getUserMedia({
        audio: { echoCancellation: true, noiseSuppression: true },
      });
      // They may have cancelled or left while the browser was asking.
      if (attempt !== this.#attempt) {
        for (const track of media.getTracks()) track.stop();
        return;
      }
      for (const track of media.getTracks()) this.local.addTrack(track);
      this.#room.joinCall();
    } catch {
      if (attempt !== this.#attempt) return;
      this.joining = false;
      this.#on.warning("Den couldn't use your microphone. Check your browser's permission for this site.");
      this.#on.changed();
    }
  }

  leave() {
    if (this.active || this.joining) this.#room.leaveCall();
    this.stop();
  }

  // Ends the call on this device and turns off the mic and camera.
  stop() {
    this.#attempt++;
    this.active = this.joining = this.muted = false;
    clearInterval(this.#refreshTimer);
    for (const id of [...this.peers.keys()]) this.#closePeer(id);
    for (const track of this.local.getTracks()) {
      track.stop();
      this.local.removeTrack(track);
    }
    this.#access = null;
    this.#on.changed();
  }

  full() {
    if (!this.joining) return;
    this.stop();
    this.#on.warning("The call is full. Up to 4 people can join.");
  }

  setAccess(access) {
    this.#access = access;
    for (const peer of this.peers.values()) peer.pc.setConfiguration(this.#config());
  }

  setLegs(list) {
    this.legs = new Map(list.map(({ id, leg }) => [id, leg]));
    const mine = this.legs.get(this.#room.id);

    if (mine && this.joining) {
      this.joining = false;
      this.active = true;
      clearInterval(this.#refreshTimer);
      this.#refreshTimer = setInterval(() => this.#room.refreshCall(), REFRESH_EVERY);
    } else if (!mine && this.active) {
      this.stop();
      return;
    }

    if (this.active) {
      for (const [id, peer] of this.peers) {
        if (this.legs.get(id) !== peer.leg || peer.myLeg !== mine) this.#closePeer(id);
      }
      for (const [id, leg] of this.legs) {
        if (id !== this.#room.id && !this.peers.has(id)) this.#openPeer(id, leg, mine);
      }
    }
    this.#on.changed();
  }

  toggleMute() {
    this.muted = !this.muted;
    for (const track of this.local.getAudioTracks()) track.enabled = !this.muted;
    this.#announce();
    this.#on.changed();
  }

  async toggleCamera() {
    if (!this.active || this.#cameraBusy) return;
    this.#cameraBusy = true;
    try {
      if (this.cameraOn) {
        for (const track of this.local.getVideoTracks()) {
          track.stop();
          this.local.removeTrack(track);
        }
      } else {
        const attempt = this.#attempt;
        const media = await navigator.mediaDevices.getUserMedia({ video: VIDEO });
        const [track] = media.getVideoTracks();
        if (attempt !== this.#attempt) {
          track.stop();
          return;
        }
        this.local.addTrack(track);
      }
      await Promise.all([...this.peers.values()].map((peer) => this.#sendTracks(peer)));
      this.#announce();
    } catch {
      this.#on.warning("Den couldn't use your camera. Check your browser's permission for this site.");
    } finally {
      this.#cameraBusy = false;
      this.#on.changed();
    }
  }

  #config() {
    return { iceServers: [this.#access], iceTransportPolicy: "relay", bundlePolicy: "max-bundle" };
  }

  #openPeer(id, leg, myLeg) {
    if (!this.#access) return;
    const pc = new RTCPeerConnection(this.#config());
    const peer = {
      id,
      leg,
      myLeg,
      pc,
      offers: this.#room.id < id,
      stream: new MediaStream(),
      state: "connecting",
      muted: false,
      camera: false,
      restarts: 0,
      candidates: [],
      work: Promise.resolve(),
    };
    this.peers.set(id, peer);

    pc.ontrack = ({ track }) => {
      peer.stream.addTrack(track);
      this.#on.changed();
    };
    pc.onicecandidate = ({ candidate }) => {
      if (!candidate?.candidate || !isRelay(candidate.candidate)) return;
      this.#signal(peer, {
        candidate: {
          candidate: hideAddress(candidate.candidate),
          sdpMid: candidate.sdpMid,
          sdpMLineIndex: candidate.sdpMLineIndex,
        },
      });
    };
    pc.onconnectionstatechange = () => {
      peer.state = pc.connectionState;
      if (peer.state === "connected") {
        peer.restarts = 0;
        this.#signal(peer, { media: this.#media() });
      }
      if (peer.state === "failed" && peer.offers && peer.restarts < MAX_RESTARTS) {
        peer.restarts++;
        this.#do(peer, () => this.#offer(peer, { iceRestart: true }));
      }
      this.#on.changed();
    };

    if (peer.offers) {
      pc.addTransceiver("audio", { direction: "sendrecv" });
      pc.addTransceiver("video", { direction: "sendrecv" });
      this.#do(peer, async () => {
        await this.#sendTracks(peer);
        await this.#offer(peer);
      });
    }
  }

  #closePeer(id) {
    const peer = this.peers.get(id);
    this.peers.delete(id);
    if (!peer) return;
    peer.pc.ontrack = peer.pc.onicecandidate = peer.pc.onconnectionstatechange = null;
    peer.pc.close();
  }

  // Runs one connection step at a time for each person.
  #do(peer, step) {
    peer.work = peer.work
      .then(() => (this.peers.get(peer.id) === peer ? step() : undefined))
      .catch(() => {
        if (this.peers.get(peer.id) === peer) {
          this.#on.warning("Part of the call couldn't connect. Try leaving the call and joining again.");
        }
      });
  }

  async #offer(peer, options) {
    await peer.pc.setLocalDescription(await peer.pc.createOffer(options));
    this.#signal(peer, { description: cleanDescription(peer.pc.localDescription) });
  }

  // Swapping tracks on existing senders lets the camera turn on and off without
  // making a new offer.
  async #sendTracks(peer) {
    for (const transceiver of peer.pc.getTransceivers()) {
      const { kind } = transceiver.receiver.track;
      const track = this.local.getTracks().find((each) => each.kind === kind) ?? null;
      await transceiver.sender.replaceTrack(track);
    }
  }

  async #limitBitrate(peer) {
    for (const { sender, receiver } of peer.pc.getTransceivers()) {
      const parameters = sender.getParameters();
      if (!parameters.encodings?.length) continue;
      parameters.encodings[0].maxBitrate = MAX_BITRATE[receiver.track.kind];
      await sender.setParameters(parameters);
    }
  }

  #media() {
    return { muted: this.muted, camera: this.cameraOn };
  }

  #announce() {
    for (const peer of this.peers.values()) this.#signal(peer, { media: this.#media() });
  }

  #signal(peer, body) {
    this.#room.sendSignal(peer.id, { ...body, fromLeg: peer.myLeg, toLeg: peer.leg });
  }

  receive(from, message) {
    const peer = this.peers.get(from);
    // Ignore late messages from an earlier call.
    if (!peer || message?.fromLeg !== peer.leg || message.toLeg !== peer.myLeg) return;

    if (message.media) {
      peer.muted = message.media.muted === true;
      peer.camera = message.media.camera === true;
      this.#on.changed();
    } else if (message.description) {
      this.#do(peer, () => this.#acceptDescription(peer, message.description));
    } else if (message.candidate) {
      this.#do(peer, () => this.#acceptCandidate(peer, message.candidate));
    }
  }

  async #acceptDescription(peer, description) {
    const { pc } = peer;
    if (description.type !== (peer.offers ? "answer" : "offer")) return;
    await pc.setRemoteDescription(cleanDescription(description));
    if (!peer.offers) {
      for (const transceiver of pc.getTransceivers()) transceiver.direction = "sendrecv";
      await this.#sendTracks(peer);
      await pc.setLocalDescription(await pc.createAnswer());
      this.#signal(peer, { description: cleanDescription(pc.localDescription) });
    }
    for (const candidate of peer.candidates.splice(0)) await this.#addCandidate(pc, candidate);
    // Some browsers don't support this limit. The call still works without it.
    await this.#limitBitrate(peer).catch(() => {});
  }

  async #acceptCandidate(peer, candidate) {
    if (typeof candidate.candidate !== "string" || !isRelay(candidate.candidate)) return;
    if (peer.pc.remoteDescription) await this.#addCandidate(peer.pc, candidate);
    else if (peer.candidates.length < 100) peer.candidates.push(candidate);
  }

  // After a restart, a candidate from the previous attempt can arrive late. It's
  // safe to skip it.
  #addCandidate(pc, candidate) {
    return pc.addIceCandidate(candidate).catch(() => {});
  }
}
