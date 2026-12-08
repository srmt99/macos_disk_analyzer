# Storage Analyzer

Shows what takes up the space on this Mac as a sunburst chart you can click into.

## Build

macOS only. Needs Go and the Xcode command line tools.

    go build -o storage-analyzer .

## Run

    ./storage-analyzer            # your home folder
    ./storage-analyzer ~/code     # any folder
    ./storage-analyzer -disk      # the whole startup disk

It scans, opens the page in your browser and keeps running until you press
Ctrl+C. The page is only reachable from this Mac.

Other flags: `-port 7979`, `-no-open`, `-summary` (print the result in the
terminal instead of opening a page), `-workers N`.

## Using the page

- Click a slice, or a row in the list, to go into that folder. Click the centre,
  a name in the path at the top, or press Backspace to go back up.
- "Show in Finder" (the folder icon on each row) selects the item in Finder, where you
  can delete it. The page itself never deletes anything.
- "Largest files overall" lists the biggest files of the whole scan.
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
  Give your terminal app Full Disk Access (System Settings → Privacy &
  Security) to include them; folders of the system or other users also need
  `sudo`.

## Code

`scan.go` walks the folders, `bulk.go` is the fast macOS directory read,
`server.go` serves the page and its data, `web/index.html` is the page.
