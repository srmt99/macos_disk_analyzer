package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func human(n int64) string {
	const unit = 1000 // decimal units, like Finder and About This Mac
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

// startScan prepares the scan of a folder, or of the whole startup disk.
func startScan(path string, wholeDisk bool) (*Scan, error) {
	if wholeDisk || path == "/" {
		return newDiskScan(), nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", abs)
	}
	if abs == "/" || abs == dataVolume {
		return newDiskScan(), nil
	}
	return newScan(abs), nil
}

func main() {
	home, _ := os.UserHomeDir()
	wholeDisk := flag.Bool("disk", false, "scan the whole startup disk instead of one folder")
	summary := flag.Bool("summary", false, "print the result in the terminal and exit (no web page)")
	port := flag.Int("port", 7979, "port for the local web page")
	flag.IntVar(&scanWorkers, "workers", 0, "folders read in parallel (default: two per CPU core, at most 32)")
	noOpen := flag.Bool("no-open", false, "do not open the browser")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: storage-analyzer [flags] [folder]\n\nScans a folder (default: your home folder) and shows what takes up the space.\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	path := home
	if flag.NArg() > 0 {
		path = flag.Arg(0)
	}

	if *summary {
		sc, err := startScan(path, *wholeDisk)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		sc.run()
		printSummary(sc)
		return
	}

	asApp := inAppBundle()
	if err := serve(path, *wholeDisk, *port, !*noOpen, asApp); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		if asApp {
			alert("Storage Analyzer could not start: " + err.Error())
		}
		os.Exit(1)
	}
}

// inAppBundle reports whether the program runs as Storage Analyzer.app, that
// is, was started by double-click rather than from a terminal.
func inAppBundle() bool {
	exe, err := os.Executable()
	return err == nil && strings.Contains(exe, ".app/Contents/MacOS/")
}

// alert shows a message when there is no terminal to print it in.
func alert(msg string) {
	msg = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(msg)
	exec.Command("/usr/bin/osascript", "-e", `display alert "Storage Analyzer" message "`+msg+`"`).Run()
}

func printSummary(sc *Scan) {
	label := sc.Path
	if sc.WholeDisk {
		label = "This Mac"
	}
	fmt.Printf("%s  %s\n", human(sc.Root.size.Load()), label)
	fmt.Printf("%d files, %d folders, scanned in %.1fs", sc.Root.count.Load(), sc.nDirs.Load(), time.Duration(sc.duration.Load()).Seconds())
	if n := sc.nErrs.Load(); n > 0 {
		fmt.Printf(", %d folders could not be read", n)
	}
	if n := sc.Root.shared.Load(); n > 0 {
		fmt.Printf("\n%s more belongs to copies that share their space with a file counted above", human(n))
	}
	fmt.Printf("\n\n")
	dirs := append([]*Dir(nil), sc.Root.dirs...)
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].size.Load() > dirs[j].size.Load() })
	for i, d := range dirs {
		if i == 25 {
			break
		}
		fmt.Printf("%10s  %s/\n", human(d.size.Load()), d.name)
	}
}
