# SSD Write Watcher

A small background watcher for macOS and Windows. It warns you when an app writes
an abnormal amount of data to your SSD, so a runaway bug gets stopped after a few
gigabytes instead of hundreds of terabytes.

It runs with about 10 MB of memory and near-zero CPU. Every 10 seconds it reads one
write counter per process and one per disk, then compares rolling 1-hour and
24-hour totals against your limits.

## What happens when something goes wrong

When an app goes over a limit, a warning names it and shows how much it wrote, your
limit, how fast it is writing now, and which processes are doing it. You pick one of:

| Choice | macOS button | Windows button | Effect |
|---|---|---|---|
| Quit it | Quit Processes | Yes | Terminates the processes writing right now. If they come back and keep writing, you get warned again. |
| Remind me later | Remind Me Later | No | Asks again after `remindAfterMinutes` (default 60) if it is still over the limit. |
| Mute for a day | Mute 24h | Cancel | No warnings, and no auto-quit, for this app for 24 hours. |

Helper processes count toward their app. For example, every `Antigravity Helper`
process counts as Antigravity, and WebView2 processes on Windows count toward the
app that started them.

A second check watches the total written to the disks themselves. It catches writers
the per-app check can't see: system processes, other users' processes, and processes
that start and exit between two samples. Its warning shows which disk took the writes
(for example "Internal SSD · APPLE SSD AP1024Z" or "External SSD · Samsung PSSD T7") and,
on macOS, how much of it was memory swap.

When swap is at least a quarter of those writes, the macOS warning also lists the apps
that used the most memory while the Mac was swapping, including ones that have since
quit. Treat them as likely causes: macOS doesn't record whose memory it moved to disk.

On macOS the warning is its own window that stays above other windows until you
answer. It also shows how long a typical SSD would last at the current pace. Close it with its close button, Esc or ⌘W (the same as Remind Me Later), or
use "Open Activity Monitor" to look closer. Unanswered, it closes itself after 30
minutes. It runs as a short-lived separate process, so the watcher itself stays small.

## Install

### macOS

```bash
./build.sh
```

```bash
dist/macos/ssdwatch install
```

This copies the binary to `~/Library/Application Support/SSDWriteWatcher/` and adds
a LaunchAgent, so the watcher starts now and at every login.

### Windows

`./build.sh` (on a Mac, with `brew install msitools`) makes one installer per kind of PC:

- `dist/SSDWriteWatcher-x64.msi` for most PCs (Intel and AMD)
- `dist/SSDWriteWatcher-arm64.msi` for ARM laptops (Snapdragon)

Copy it to the PC and double-click it, then click **Next** and **Install**. It installs
for your account only and needs no admin rights. It puts the watcher in
`%LOCALAPPDATA%\SSDWriteWatcher\`, registers it to start at every sign-in, adds it to
**Settings > Apps**, and starts it. The last page of the installer and a Windows
notification both say it is running. Opening a newer `.msi` later upgrades it in place.
If 1.0.3 is installed, uninstall it first: its installer can't hand over to a newer one.

The Start menu gets a **SSD Write Watcher** folder with:

- **What is writing to disk**: the live `top` view
- **Settings**: opens `config.json` in Notepad
- **Warning history**: opens `events.log`

The watcher checks its sign-in entry when it starts and once an hour, and puts it back
if something removed or changed it. It writes the entry only when it is wrong. If you
turn the watcher off in Task Manager's **Startup apps** tab, that choice is respected.

For terminal use (`top`, `disks`, `run --dry-run`), there's also a separate
command-line build, `dist/ssdwatch-cli-x64.exe` (or `-arm64`). It is never installed:
run it from wherever you saved it.

Unless the build was signed (below), SmartScreen may say "Windows protected your
PC". Click **More info > Run anyway**. Some antivirus programs flag unsigned tools that
watch and can stop other processes. If yours does, please report it to the vendor as a
false positive.

To sign the Windows files, install [jsign](https://ebourg.github.io/jsign/)
(`brew install jsign`) and set these before running `./build.sh`:

- `SIGN_KEYSTORE`: the keystore, such as a `.p12` file (unset: the build is unsigned)
- `SIGN_STORETYPE`: jsign's store type, `PKCS12` by default (`TRUSTEDSIGNING`,
  `CRYPTOCERTUM` and others work too)
- `SIGN_STOREPASS`, `SIGN_ALIAS`, `SIGN_CERTFILE`: passed to jsign when set
- `SIGN_TSAURL`: the timestamp server, DigiCert's by default

### Uninstall

- **macOS:** `ssdwatch uninstall`
- **Windows:** **Settings > Apps > SSD Write Watcher > Uninstall**. Your settings and
  warning history stay in `%APPDATA%\SSDWriteWatcher\`; delete that folder to remove
  them too.

## Find what's writing right now

```bash
ssdwatch top
```

This is a live table of processes by current write speed. `ssdwatch top --sort total`
ranks by bytes written since each process started instead, which is the quickest way
to spot an app that has been quietly writing for days.

## Settings

`ssdwatch config` prints the file locations:

- macOS: `~/Library/Application Support/SSDWriteWatcher/config.json`
- Windows: `%APPDATA%\SSDWriteWatcher\config.json`

Changes are picked up within a minute, with no restart.

| Key | Default | Meaning |
|---|---|---|
| `pollSeconds` | 10 | Seconds between samples (2–300) |
| `appHourLimitGB` | 20 | Warn when one app writes this much within an hour |
| `appDayLimitGB` | 100 | Warn when one app writes this much within 24 hours |
| `diskHourLimitGB` | 60 | Warn when the disks take this much within an hour |
| `diskDayLimitGB` | 400 | Warn when the disks take this much within 24 hours |
| `autoQuitProcessHourLimitGB` | 0 (off) | Terminate any single process that writes more than this in an hour, then tell you. It is judged per process, so a process is never killed because of what other processes wrote |
| `remindAfterMinutes` | 60 | Delay for "Remind me later" |
| `includeExternalDisks` | true | Count external drives (USB, Thunderbolt, SD) in the disk totals |
| `ignore` | `[]` | App names never to warn about, as shown in the dialog (for example `"Time Machine"`) |

Set a limit to 0 to turn it off. Warnings and actions are logged to `events.log`
next to the config file.

## Its own disk writes

The watcher only reads system counters, so in normal running it writes nothing.
It writes only:

- one short line in `events.log` when it starts, stops, warns you, or acts on a choice
- the default `config.json`, once, if the file is missing
- on Windows, its sign-in entry, only when that entry is missing or wrong

A problem that repeats every sample (for example, the process list can't be read) is
logged at most once an hour. The log is capped at two 1 MB files.

`ssdwatch run --dry-run` runs in the foreground, prints warnings instead of showing
dialogs, and never terminates anything. `ssdwatch test-alert` shows a sample app
warning and `ssdwatch test-alert disk` a sample disk warning; neither stops anything.
`ssdwatch disks` lists the disks being watched and what each has written since it was
attached.

## Limits worth knowing

- **macOS:** needs macOS 13 or later. A normal user can only read the per-process counters of its own
  processes. System processes still count in the whole-disk check.
- **Windows:** per-process numbers are write requests made by the process. They can
  include pipe and device writes, not just files. The whole-disk check uses Windows'
  physical disk counters. Builds are 64-bit only.
- Processes count together only when they certainly run the same program: an app
  and its helpers, or the same script or file given by full path. Anything less
  certain (a relative script, inline code, an unfamiliar launcher) is judged on its
  own, so unrelated programs are never added together.
- Totals restart when the watcher restarts. Writes from before it started are never
  counted.

## License

Apache License 2.0: free to use, change and share, including commercially. See
[LICENSE](LICENSE).
