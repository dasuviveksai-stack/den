# Den

A private chat and calling site that runs on your Mac. It has no accounts and
doesn't save messages. Friends join with a room code, and the host approves
each person.

**Status:** Den works on one Mac. The server and encryption tests pass. Chat,
sound and video worked between two Safari windows with a real microphone and
camera. A 3-person call worked between separate WebKit sessions, using generated
audio and video. Calls between different devices, 4-person calls, other
browsers, phones and Tailscale haven't been tested. Don't rely on Den for
private conversations with friends until the Tailscale setup has been tested.

## Try it on this Mac

1. Install Go with the Apple silicon (ARM64) `.pkg` from <https://go.dev/dl/>.
   Then open a new Terminal window.
2. In this folder, start Den:

       go run .

3. Open <http://localhost:8080>. Use that exact address, because `127.0.0.1`
   won't work. To try it with two people, open a second browser window.

Press Control-C to stop Den. This closes every room.

In this mode, only this Mac can open the site.

## Let friends connect (not tested yet)

Test this with one friend before inviting everyone. The site never asks for an
email address, but everyone needs a Tailscale login. Tailscale and its admin
pages may show account details.

1. Install the **Standalone** Tailscale app from
   <https://tailscale.com/download>, then sign in. Turn on its command-line
   tool in the app's settings.
2. **Do this before turning on HTTPS:** in the Tailscale admin console, rename
   this Mac to something neutral, such as `den`. Check that your network
   (tailnet) name isn't personal either. HTTPS adds both names to public logs,
   and they can't be removed.
3. In your Tailscale access rules, let people you share this Mac with use only
   TCP 443 and TCP/UDP 3478. Adding a narrow rule doesn't cancel a broader one,
   so check the existing rules too. We'll confirm the exact rule during setup.
4. Turn on MagicDNS and HTTPS certificates in the admin console.
5. Find this Mac's Tailscale address:

       tailscale ip -4

6. Start Den with your Mac's full Tailscale name and that address:

       go run . -origin https://den.YOUR-NETWORK.ts.net -relay-ip 100.x.y.z

7. In another Terminal window, run:

       tailscale serve --bg 8080
       tailscale serve status

   **Don't use `tailscale funnel`.** It would make the site public. Check that
   the status doesn't say Funnel is on.
8. Share **only this Mac** from its menu in the admin console. Send each friend
   a separate invitation. Don't invite them to your whole network.
9. Send friends the `https://` address. Send room codes through a chat app or
   call you already trust.

If macOS asks whether Den can accept incoming connections, calls need you to
allow it. Den's relay uses only the Tailscale address you entered.

## Use it

- Open a room and send its code to your friends.
- When someone asks to join, call or text them another way. Check that you both
  see the same 20 characters, then choose **Let in**. Anyone can type any name,
  so the name alone doesn't prove who they are.
- If the host leaves, refreshes or loses connection, the room closes.
- Rooms hold up to 8 people, with up to 4 in the call. Rooms close after 12
  hours.
- Your microphone stays off until you join a call. Your camera stays off until
  you turn it on.
- Call traffic goes through the host Mac. Video for a 4-person call needs about
  3.6-4.8 Mbps each way, plus audio. If calls struggle, turn cameras off.
- Keep the Mac awake while people are using Den. This command keeps it awake
  while it's plugged in, until you press Control-C:

      caffeinate -s

  Keep the lid open too.

## Turn it off

1. Press Control-C in Den's Terminal window.
2. Run `tailscale serve reset`. Otherwise, the sharing setup can stay on in the
   background. This turns off **everything** you share with Tailscale Serve.
3. To remove someone's access, stop sharing this Mac with them in the Tailscale
   admin console. Removing them from a room doesn't do this, so they could ask
   to join again with the code. Open a new room to get a new code.

To clear Go's downloaded packages and build files for **all** your Go projects,
run `go clean -cache -modcache`.

## What's private

- Chat, names and call setup are encrypted in the browser with AES-256-GCM.
  Calls use WebRTC encryption, and the relay can't decrypt them.
- The room code never goes to the server. Knowing the code isn't enough to read
  messages, because the host's browser sends a separate key to each approved
  person.
- That key changes whenever someone joins or leaves.
- Messages stay in open pages, not in a database, cookies or browser storage.
  Den doesn't log requests, names, addresses or messages.
- The relay is designed to carry traffic only between people in the same room.
  Removing someone from the room cuts off their relay access.

## What isn't private

- **Everyone has to trust the Mac running Den.** Someone who controls it could
  change the page to steal messages or keys.
- The server can see connection times, room membership, message sizes and who
  is in a call. Tailscale can see account, device and connection information.
- People in the room can take screenshots, record calls or copy messages.
- Everyone in a room shares its key, so encryption alone doesn't prove which
  member sent a message. Den relies on the server for that.
- Closing the page removes Den's copy of the messages, but can't guarantee that
  they're wiped from the device's memory.
- Den hasn't had an independent security audit.

## Tests

Server tests:

    go vet ./...
    go test -race ./...
    go run golang.org/x/vuln/cmd/govulncheck@latest ./...

Encryption tests: run these commands, then open
<http://localhost:8090/crypto.test.html>. Press Control-C when you're done.

    cd web
    python3 -m http.server 8090 --bind 127.0.0.1
