# Vilox Device

Single-host Android, iOS and HarmonyOS automation for Go programs and local stdio MCP clients. A client owns the native launcher, execution session and device lock until release. Independent hosts use the same per-user device lock as Vilox Engine.

Use this module when a program only needs to list, prepare, observe and act on devices. For the full product with workspaces, TypeScript cases, runs, capture and the Studio UI, install [Vilox](https://github.com/vilox-io/vilox) instead; its Engine embeds the signed Device Runtime published from this repository.

When an execution host supplies an application artifact, `EnsureAppFresh` installs it once per device batch. A rebuild can reuse the same version number. The batch performs a cover install, preserves app data and surfaces installation errors. Explicit reinstall resets are separate.

## Install a published build

The distribution targets Apple silicon macOS. Installation requires Python 3, OpenSSL 3, curl, tar and shasum. The installer verifies the signed release and selects its immutable directory.

```sh
curl -fsSL https://raw.githubusercontent.com/vilox-io/vilox-device/main/cmd/vilox-device/install.sh | sh
~/.vilox-device/bin/vilox-device version
~/.vilox-device/bin/vilox-device doctor
~/.vilox-device/bin/vilox-device update
```

Configure the MCP client to launch the absolute path to that binary with argument `mcp`. Restart that client after updating. A local development archive can instead be extracted to its own directory and launched from `vilox-device/bin/vilox-device` inside it.

## MCP

Use tool `vilox_device` with the following arguments in the same stdio session. Select a real ID from the first response.

```json
{"action":"list"}
{"action":"prepare","deviceId":"DEVICE_ID"}
{"action":"observe","deviceId":"DEVICE_ID","projection":"combined"}
{"action":"act","deviceId":"DEVICE_ID","input":{"action":"tap","selector":{"text":"Continue"}}}
{"action":"release","deviceId":"DEVICE_ID"}
```

Tool `vilox_app` supports list, install (absolute path), launch, stop and uninstall (appId) on a prepared device. Launch accepts optional `arguments` (a string map) and `abilityName`. The native iOS executor supports Enter and Backspace for key actions. Home and Back depend on the platform. For a long press, pass an optional positive integer `input.durationMs`. The default is 1500 ms, which is also the HarmonyOS minimum. For a directed swipe supply `input.x`, `input.y` and `input.to` as an object with numeric x and y. If a runner exits, release its session and prepare again before observing the device. Releasing a session or ending the client closes its resources. Input failures may carry an unknown effect. Inspect the current screen before deciding how to proceed.

## Go

Add the module at the published release tag:

```sh
go get github.com/vilox-io/vilox-device@v0.1.8
```

```go
package main

import (
    "context"
    "fmt"
    "log"
    "os"

    device "github.com/vilox-io/vilox-device"
    "github.com/vilox-io/vilox-device/contracts"
)

func main() {
    if err := inspect(); err != nil { log.Fatal(err) }
}

func inspect() error {
    ctx := context.Background()
    client := device.Client{Payload: os.Getenv("VILOX_DEVICE_RUNTIME")}
    session, err := client.Open(ctx, os.Getenv("DEVICE_ID"))
    if err != nil { return err }
    defer session.Close()
    frame, err := session.Observe(ctx, contracts.ObserveTree)
    if err != nil { return err }
    fmt.Println(frame.AppContext, len(frame.Tree))
    return nil
}
```

Set `VILOX_DEVICE_RUNTIME` to the extracted Runtime directory containing `native/`, `templates/` and `device-runtime.json`. After a managed install, that is `~/.vilox-device/versions/VERSION`; keep the module version and the Runtime version identical. Use `client.List(ctx)` to obtain device IDs. Pass explicit context deadlines for bounded work.

### Android observation and gesture diagnostics

Android reports an unavailable root with an incomplete tree and unknown app
context. In that case keyboard visibility is also unknown. Match the capture
sequence to `capture_snapshot` in the same session to check whether the window
list contained an application window.

For a bound swipe, drag or gesture, a changed route stops the first contact.
The `bound_gesture_rejected` event includes the captured and live bounds. A
blocked path reports `TARGET_COVERED`. A path that remains reachable on a
changed route reports `TARGET_NOT_STABLE`. Preflight failures use fixed
`NATIVE_PREFLIGHT_*` codes.

An explicit swipe sends its ten planned movement samples in order. Each
injection uses the actual event time and the operation's original deadline.
Check the destination page or state separately to confirm the app handled it.

### HarmonyOS observation diagnostics

Each native observe request carries a host-generated `X-Vilox-Transfer-Id`. Use
`RawObservation.TransferDiagnostics()` to match a partial or complete response
to the same `VILOX_NATIVE_CONNECTION` event in the device log. The optional
`Server-Timing` metrics cover observation (including queueing), JSON and UTF-8
serialization, and compression when applied. All three occur within the host's
wait for response headers. The `request_settled` event also measures the native
socket send, which can overlap the host's body read. Delivery through the HDC
forward is confirmed by the byte counts on the host.

## Signing and building

Android uses the local JDK, Android SDK and the signing identity in `~/.vilox/android/identity`. iOS requires Xcode. Physical iOS and HarmonyOS preparation read the existing local signing profiles. See [signing configuration](SIGNING.md). Preserve the original signing identity for in-place upgrades.

```sh
python3 contracts/generate.py --check
go build ./...
go vet ./...
go test ./...
npm ci --ignore-scripts
node --test device/harmony/tests/*.test.mjs
python3 third_party/scrcpy/build.py --gradle .toolchains/gradle-9.4.1/bin/gradle --android-sdk "$ANDROID_HOME"
git diff --exit-code HEAD -- third_party/scrcpy
python3 packaging/runtime.py --gradle .toolchains/gradle-8.13/bin/gradle --output dist/runtime
python3 packaging/release.py build --runtime dist/runtime --output dist/assets
python3 packaging/release.py verify --assets dist/assets
```

Use JDK 17, Android SDK 36 with Build Tools 36.0.0, Xcode, DevEco Studio and OpenHarmony SDK. The release runner uses Gradle 9.4.1 for scrcpy (AGP 9.1.0, `SCRCPY_GRADLE`) and 8.13 for the Android executor (AGP 8.10.0, `GRADLE`). Both variables select executables. Build both HAP modules in one runtime build. Run `python3 contracts/generate.py` after changing executor inputs. For UiTest bridge changes run `python3 scripts/build-harmony.py --bridge-only` and include both bridge binaries.

The scrcpy build extracts a fresh copy of the archive pinned by `third_party/scrcpy/source.lock.json`. Add `--offline` to the scrcpy command to use the cached `third_party/scrcpy/source.tar.gz` and Gradle dependencies. The build publishes `build/scrcpy-server` only after matching the reviewed `artifact.json`. For an intentional baseline change, review the source lock and license, run the same build with `--update-receipt`, inspect `git diff -- third_party/scrcpy`, then rebuild without the flag. Review server version changes with the Android preview client.

Both archives include `native/compliance/sbom.json` with the Android release graph and Harmony runtime declarations. Referenced license texts and provenance files are relative to `native/compliance/`. Runtime packaging uses the verified Apache 2.0 text cached under `.checks/license-source-cache/` by the mobile collector. Unresolved entries block release.

Set VERSION before building. Build each release once and reuse its Runtime archive for the matching Vilox module pin. For public distribution pass `--signing-key` to the release build with the matching external Ed25519 PKCS8 PEM and publish both archives, SHA256SUMS and SHA256SUMS.sig under the matching v-prefixed tag. Unsigned builds are local candidates.

## License

Vilox Device is licensed under the [MIT Non-Commercial License](LICENSE): free for personal, academic, educational and community use; commercial use of any kind requires a separate written license from the copyright holder. See [NOTICE](NOTICE) for third-party components and their own license information.

### iOS preview helper

The macOS host builds `cmd/vilox-ios-preview` from the same revision as
the iOS provider and embeds the adjacent Info.plist. Only the helper links
CoreMediaIO. Its private session header carries the encoded dimensions
followed by two big-endian 32-bit input dimensions. This keeps every frame
associated with its own touch coordinate space across rotation.
