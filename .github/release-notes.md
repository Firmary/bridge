**Beta and unsigned.** Firmary Bridge connects your own Claude, ChatGPT or Google plan to Firmary. This build isn't signed by
Apple or Microsoft yet, so your computer warns the first time you open it. A signed build is coming.

**New in 0.3.9:** when your Google plan runs out of Gemini quota, Firmary now knows when it comes back, from the time
Antigravity gives, and waits until then. Firmary also sees which Google account Antigravity signed in with. If Google
ever suspends that account, Firmary lifts the hold only when the same account signs back in. The Bridge reads both from
what Antigravity prints and still never opens Antigravity's sign-in.

**0.3.8:** Firmary Bridge can run Gemini on your own Google plan, through Google's Antigravity app (`agy`)
installed on your computer. Install it from antigravity.google; the Bridge doesn't download it or change it.
Antigravity signs you in itself and keeps your sign-in; the Bridge only asks it whether you're signed in, your plan and which models you
have. Firmary's instructions and tools are added the ways Antigravity supports, and anything else Antigravity asks to
do on your computer during a chat is declined. Gemini shows up in Firmary's Settings › Connections once Firmary turns
it on there.

**0.3.7:** Firmary Bridge now asks Codex which ChatGPT account is signed in (your plan, workspace and email)
instead of opening Codex's sign-in file to find out. Your sign-in stays with Codex and the Bridge never sees it,
the same way Claude Code already tells the Bridge who is signed in. Nothing changes for you: you stay signed in.

**0.3.6:** the assistant inside Firmary can now use Firmary itself. When your firm turns this on, a chat
that runs through Firmary Bridge can look up and change the firm's records (clients, tasks, documents and more) with
exactly your access, and every change waits for approval in Firmary first. Firmary gives each chat its own short-lived
access that ends with that chat. It stays on your computer only while the chat runs (for Claude, in a private file
the Bridge deletes when Claude finishes) and is never written to the Bridge's log. Answers that
come after a lookup now start a new paragraph instead of running on.

**0.3.5** named the Linux desktop package `firmary-bridge` (it replaces an installed `firmary-link` package in
place), stopped Firmary Bridge flashing console windows on Windows while it checks your sign-in, and made updates
accept downloads only from this repo's own release of that version.

**0.3.4** kept the first connection after pairing from dropping, and let a Claude sign-in started from Firmary finish
with the code pasted into Firmary. **0.3.3** made the server line work on any 64-bit Linux, with or without systemd.

**0.3.2** renamed Firmary Link to **Firmary Bridge**. A computer that already has it updates by itself and stays
paired, signed in and set to open at login. On a server, the command is still `firmary-link`.

## Install

- **Mac:** open `Firmary-Bridge.dmg` and drag **Firmary Bridge** to **Applications**, then open it. The first time,
  macOS blocks it: open **System Settings › Privacy & Security**, scroll down and click **Open Anyway**.
- **Windows:** run `Firmary-Bridge-Setup.exe`. If SmartScreen says "Windows protected your PC", click **More info ›
  Run anyway**.
- **Linux desktop:** download `firmary-bridge_amd64.deb` (`firmary-bridge_arm64.deb` for Arm), then open it and
  choose **Install**, or run `sudo apt install ./firmary-bridge_*.deb` in its folder. It upgrades an installed
  `firmary-link` package in place.
- **Linux server or VPS:** in Firmary, open Settings › Connections › Add a server and paste the one line it shows
  (it carries your pairing code), then confirm the code in Firmary:

  ```sh
  curl -fsSL https://github.com/Firmary/bridge/releases/latest/download/install.sh | sh -s -- --code ABCD-EFGH
  ```

To pair the app on a Mac, Windows or Linux desktop, choose **Enter pairing code…** in its menu (it asks by itself the
first time) and type the code Firmary shows.

Once installed, Firmary Bridge updates itself quietly from this release's signed `manifest.json`.

## Files

| File                                                                                  | For                                                        |
| ------------------------------------------------------------------------------------- | ---------------------------------------------------------- |
| `Firmary-Bridge.dmg`                                                                  | Mac (Apple silicon and Intel), macOS 13 or later           |
| `Firmary-Bridge-Setup.exe`                                                            | Windows 10 and 11 (x64 and Arm)                            |
| `firmary-bridge_amd64.deb`, `firmary-bridge_arm64.deb`                                | Linux desktop (Debian, Ubuntu)                             |
| `firmary-bridge_<version>_amd64.deb`, `firmary-bridge_<version>_arm64.deb`            | The same two, with the version in the name                 |
| `install.sh`, `firmary-link-linux-x64.tar.gz`, `firmary-link-linux-arm64.tar.gz`      | Linux server; the tarballs are what `install.sh` downloads |
| `firmary-link-darwin-universal`, `firmary-link-linux-*`, `firmary-link-windows-*.exe` | The app on its own, used by updates                        |
| `manifest.json`, `manifest.json.sig`                                                  | The signed update manifest                                 |
| `checksums.txt`                                                                       | SHA-256 of every other file                                |

To check a download: `sha256sum -c checksums.txt --ignore-missing` (Mac: `shasum -a 256 -c checksums.txt
--ignore-missing`). `install.sh` checks its download for you.
