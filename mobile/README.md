# Mobile — Monarr on iOS and Android

Companion to the root [README](../README.md) (server setup) and
[usage guide](../docs/usage.md) (what every workflow does) — this is how to
run, test, and ship the native app.

The app is one Expo/React Native codebase that produces native Android and
iOS binaries. It connects to an existing Monarr server over `/api/v1`; no
Monarr data or metadata provider keys live on the phone.

## What the app owns

- Library browsing, filtering, item detail, item/profile/location editing,
  season monitoring, additional quality copies, and search-now.
- Interactive search: every release the indexers return for an item, a
  season pack, one episode, a quality copy, or a book edition, with rejection
  reasons kept visible and Grab on any row (`src/screens/ReleaseSearchScreen.tsx`).
- Discover and metadata search, including full-synopsis previews, verified
  database links, and root/profile choices retained when returning from Add
  options to the preview. Read full synopsis opens details without adding;
  Quick Add opens options with the complete synopsis above them. The modal
  measures its own safe area so Close stays below the status bar.
- Wanted items, backlog search, active and retained activity, and the
  calendar agenda — poster rows with episode, air time, network and status,
  loading further ahead as you scroll.
- Server status and health, with a handoff to the web UI for administration.
- Automatic first-run Wi-Fi discovery over DNS-SD and camera-based pairing by
  QR.
- Confirmed bulk clearing for retained failures under Activity → Failed.
- Per-device Classic/Plex/Theater/Marquee layout, color schemes, independent
  Auto/Light/Dark appearance, and Small/Medium/Large item-size choices.
- One saved server address and API key. The API key is stored with Android
  Keystore or iOS Keychain through Expo SecureStore.

The native app assigns existing root folders and quality profiles to items and
copies, but does not define those resources or configure indexers, download
clients, notifiers, or server security. Those system-level changes remain in
the full web interface.

## Run it on a device

Expo SDK 57 requires Node 22.13 or newer. Monarr itself must already be
reachable from the phone by LAN, VPN, or HTTPS reverse proxy.

```bash
cd mobile                 # native app workspace
npm ci                    # exact dependencies from package-lock.json
npm start                 # show the Expo QR code and simulator controls
```

Open the development QR code with Expo Go, or press `i` / `a` for an available
iOS Simulator / Android emulator. In a native build, the connection screen
immediately browses `_monarr._tcp` with DNS-SD and displays verified servers as
they answer. The server supplies its real service port and resolved IPv4/IPv6
addresses; the app never assumes a subnet size or probes an address range.
DNS-SD may be blocked by guest Wi-Fi, VLAN isolation, or a VPN. A Docker
install must run the host-network `monarr-discovery` companion included in the
server's v0.18.5 Compose template; multicast cannot leave the main container's
bridge. QR and manual entry remain visible while the scan runs and remain
available when the server is otherwise reachable.

For QR pairing, open **Monarr web → Access → Mobile pairing → Show pairing
QR**, enter the address the phone can reach, then choose **Scan pairing QR**
in the native app. The code includes the API key, so show it only to a trusted
device.

For manual entry, `localhost` points at the phone, not the Monarr host. A bare
direct host such as `192.168.1.20` automatically uses Monarr's default port,
`7676`; explicit ports and HTTPS reverse-proxy URLs are preserved. Bracket a
literal IPv6 address when including a port: `http://[fd12:3456::20]:7676`.

On first connect, copy the key from **Monarr web → Access → API access →
Reveal**. The key is optional only while native API authentication is off.
An `http://` LAN address is supported for homelabs; use HTTPS or a trusted VPN
for access outside the local network because cleartext HTTP exposes the API
key in transit.

To install a self-contained build on a paired iPhone, use the Release device
script and choose the phone when prompted:

```bash
npm run ios:device
```

Release builds embed the JavaScript bundle and keep working when this Mac and
Metro are offline. Xcode and `expo run:ios` default to Debug; a Debug build is
only for active development and will stop at the splash screen with “No script
URL provided” whenever Metro is not running.

Under **More → Display**, Layout switches among Classic, Plex, Theater, and
Marquee. Classic is the native navigation the app shipped before this
selector. Plex uses a stronger bottom bar on phones and a pinned rail on
tablets; Theater moves primary navigation into a top deck; Marquee (a trial of
[the Marquee design](../docs/MARQUEE_DESIGN_CONTRACT.md)) uses a floating pill
tab bar on phones, the Plex rail path on tablets, and the suite status
vocabulary on Activity and the item status panel. Color scheme offers Classic,
Terminal, noirr, Amber, Giallo, Silver, Void, VHS, Paper, Tide, and Marquee. Appearance
starts on Auto, follows the device's light/dark setting, and resolves an
unspecified system setting to dark; Void and VHS always stay dark. Item size
still changes both Library tiles and Discover results, with Medium preserving
their previous density. Every choice persists on that device.

## Verify a change

```bash
make test-mobile           # strict TypeScript + Vitest
make mobile-export         # Expo Doctor + production JS bundles for both OSes
```

`make mobile-export` is the local no-credentials build gate. A green run
means Metro compiled the application for both native runtimes; it does not
produce signed store archives. The root repository gate still applies to
changes that touch shared server or web behavior.

## Expo SDK alignment

Expo Doctor's dependency check compares installed packages with the SDK
patches Expo has published *today*, so an Expo patch release can make an
unchanged tree fail. CI therefore runs that one check only when a change
edits `mobile/package.json` or `mobile/package-lock.json` (or when the base
cannot be determined); every other Expo Doctor check always runs. A change
that edits mobile dependencies while Expo has newer patches out must align
them too:

```bash
cd mobile
npx expo install --fix     # move Expo-managed packages to the SDK's patches
npx expo install --check   # confirm nothing is left
```

The **Expo SDK alignment** workflow (`.github/workflows/expo-align.yml`) does
this daily on `main`. When Expo has published patches, it applies the fix,
proves it with the mobile checks, Expo Doctor and the bundle export, pushes it
to `bot/expo-sdk-align`, starts Tests there and keeps the issue *Mobile
dependencies are behind the Expo SDK* open with a link to open the pull
request. Actions may not open pull requests in this repository, so a person
or agent opens it and merges it through the normal required checks. If the
fix alone does not pass, nothing is pushed and the issue asks for a manual
alignment. If Tests cannot be started on the branch, the issue
says so; opening the pull request starts them. While the alignment is
unchanged, later runs only make sure the issue exists. The issue closes
itself once `main` matches the SDK again.

## Build installable and store binaries

The checked-in [`eas.json`](eas.json) has two profiles:

| Profile | Android | iOS | Use |
|---|---|---|---|
| `preview` | installable APK | internal ad-hoc build | testers and real-device QA |
| `production` | signed AAB | signed IPA | Play Console and App Store Connect |

```bash
cd mobile
npx eas-cli@latest login
npx eas-cli@latest build --platform all --profile preview
npx eas-cli@latest build --platform all --profile production
```

The first production build asks for the Expo project and store signing
credentials. Those belong to the release owner and are never committed.
After real-device QA, submit with `eas submit --platform android` and
`eas submit --platform ios`; iOS enters TestFlight before App Review.

## Layout

- [`App.tsx`](App.tsx) — connection lifecycle, stack state, and layout-aware
  navigation chrome.
- [`src/api.ts`](src/api.ts) — typed `/api/v1` client and error handling.
- [`src/storage.ts`](src/storage.ts) — keychain/keystore connection storage.
- `src/screens/` — one native screen per daily workflow.
- `src/components/` — themed controls and media cards shared by screens.
- [`app.json`](app.json) — native identifiers, LAN discovery, camera access,
  icons, splash, and secure-storage plugins.
- [`eas.json`](eas.json) — preview and production signing/build profiles.
