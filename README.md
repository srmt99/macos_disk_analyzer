# Disk Analyzer

Shows what takes up the space on your Mac as a sunburst chart you can click
into, so you can find the biggest folders and files.

It is fast, and scans breadth-first, level by level, in parallel: the top
folders appear almost at once and keep filling in while the deeper scan
carries on, so you can see what is using the space very quickly.

## Use it

1. Download this repository (**Code → Download ZIP**, or `git clone`).
2. Double-click **Disk Analyzer**.

It scans your home folder and opens the page in your browser. There is no
window and no Dock icon; the page is the app. It stops when you press Quit on
the page, or a minute after you close its tab. Opening it again while it runs
just shows the page again.

It runs on macOS 12 or later, on Apple silicon and Intel. Nothing leaves your
Mac: the page is served to your Mac only and the app contacts nothing else.

macOS asks two things the first time:

- **"Apple could not verify…"** A downloaded copy does not open straight away,
  because the app is not notarized by Apple (that takes a paid developer
  account). If you see a dialog like this:

  <img src="docs/gatekeeper-not-opened.png" width="260" alt="“Disk Analyzer.app Not Opened — Apple could not verify Disk Analyzer.app is free of malware”">

  fix it in System Settings → Privacy & Security: scroll down to Security and
  press **Open Anyway**, as shown here:

  <img src="docs/gatekeeper-open-anyway.png" width="640" alt="Privacy & Security settings, with Open Anyway under Security highlighted">

  On macOS 14 and earlier, right-click the app and choose Open instead. A copy
  from `git clone`, or one you build yourself, opens without this step.

  You do not have to take the download on trust. This code is open source
  (MIT) and everything is in `src/`, so anyone can read it and check what it
  does — and build the app themselves with `./src/build-app.sh`. The SHA-256
  of the release zip is listed in the release notes, so you can check your
  download matches it.
- **Access to Desktop, Documents and Downloads.** For complete numbers give
  Disk Analyzer Full Disk Access instead (System Settings → Privacy &
  Security → Full Disk Access).

## Using the page

- Click a slice, or a row in the list, to go into that folder. Click the centre,
  a name in the path at the top, or press Backspace to go back up.
- "Show in Finder" (the folder icon on each row) selects the item in Finder, where you
  can delete it. The page itself never deletes anything.
- "Largest files overall" lists the biggest files of the whole scan.
- "Scan another folder…" scans any folder, or the whole startup disk.
- After deleting things, press Rescan.

## What the numbers mean

- Sizes are space taken on disk, in the same decimal units Finder uses.
- A file with several hard links, or with identical copy-on-write copies
  (clones, which Finder, `uv` and `pnpm` create), takes its space once. It is
  counted at the first copy the scan meets; the other copies count as zero and
  their folder says how much of it is such copies. Deleting only the counted
  copy therefore frees nothing while another copy exists.
- A whole-disk scan adds the volumes macOS manages itself as single blocks, so
  its total equals the disk's used space.
- Folders macOS refuses to open are listed under "folders couldn't be read".
  Give Disk Analyzer Full Disk Access to include them. Folders of the system
  or of other users stay unreadable unless you run it from a terminal with
  `sudo`.

## Build it yourself

Needs Go and the Xcode command line tools.

    ./src/build-app.sh

rebuilds `Disk Analyzer.app` from the source in `src/`. Run it after changing
the source, so the app here matches it. macOS ties the app's permissions to
the exact build, so it asks for them again after a rebuild.

To change the icon:
`swift src/bundle/make-icon.swift picture.png src/bundle/AppIcon.icns`, then
build again.

## Run from a terminal

    cd src
    go build -o disk-analyzer .
    ./disk-analyzer            # your home folder
    ./disk-analyzer ~/code     # any folder
    ./disk-analyzer -disk      # the whole startup disk

It scans, opens the page in your browser and keeps running until you press
Ctrl+C or Quit on the page.

Other flags: `-port 7979`, `-no-open`, `-summary` (print the result in the
terminal instead of opening a page), `-workers N`.

## Code

Everything is in `src/`: `scan.go` walks the folders, `bulk.go` is the fast
macOS directory read, `server.go` serves the page and its data,
`web/index.html` is the page, and `bundle/` holds the app's icon and settings.

## License

MIT. Use it, change it, share it; see [LICENSE](LICENSE).
