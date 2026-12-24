package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
)

const version = "1.0.6"

const usage = `ssdwatch %s — warns you when an app writes a dangerous amount of data to your SSD.

Usage:
  ssdwatch install            start watching now and at every login
  ssdwatch uninstall          stop watching and remove the login item
  ssdwatch top [flags]        live list of processes writing to disk
       --sort total            rank by bytes written since each process started
       --once                  print one table and exit
  ssdwatch run [--dry-run]    run the watcher in the foreground
  ssdwatch test-alert [disk]  show a sample warning (for an app, or for all disks)
  ssdwatch config             print the config and log file locations
  ssdwatch version
`

func main() {
	if len(os.Args) < 2 {
		if runSetup() {
			return
		}
		fmt.Fprintf(os.Stderr, usage, version)
		os.Exit(2)
	}
	prepareConsole(os.Args[1], os.Args[2:])
	if err := dispatch(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "ssdwatch:", err)
		os.Exit(1)
	}
}

func dispatch(cmd string, args []string) error {
	switch cmd {
	case "run":
		opts, err := parseRunFlags(args, os.Stderr)
		if err != nil {
			return err
		}
		path := opts.config
		if path == "" {
			if path, err = defaultConfigPath(); err != nil {
				return err
			}
		}
		if opts.installed {
			announceInstalled()
		}
		return runDaemon(path, opts.dryRun)
	case "stop":
		return stopAgent()
	case "top":
		return runTop(args)
	case "install":
		return installAgent()
	case "uninstall":
		return uninstallAgent()
	case "test-alert":
		return testAlert(len(args) > 0 && args[0] == "disk")
	case "alert-window":
		return runAlertWindow()
	case "config":
		path, err := defaultConfigPath()
		if err != nil {
			return err
		}
		dir, _ := appDir()
		fmt.Printf("config: %s\nevents: %s\n", path, dir+string(os.PathSeparator)+"events.log")
		return nil
	case "disks":
		return printDisks()
	case "version", "--version", "-v":
		fmt.Println("ssdwatch", version)
		return nil
	case "help", "--help", "-h":
		fmt.Printf(usage, version)
		return nil
	default:
		fmt.Fprintf(os.Stderr, usage, version)
		return fmt.Errorf("unknown command %q", cmd)
	}
}

type runOptions struct {
	dryRun    bool
	config    string
	installed bool
}

func parseRunFlags(args []string, errOut io.Writer) (runOptions, error) {
	var opts runOptions
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.BoolVar(&opts.dryRun, "dry-run", false, "print warnings instead of showing dialogs, never terminate anything")
	fs.StringVar(&opts.config, "config", "", "config file path")
	fs.BoolVar(&opts.installed, "installed", false, "announce that the installer just set it up")
	return opts, fs.Parse(args)
}

func printDisks() error {
	src, err := newSource()
	if err != nil {
		return err
	}
	defer src.close()
	disks, err := src.disks(nil, true)
	if err != nil {
		return err
	}
	for _, d := range disks {
		fmt.Printf("%-40s %s written since attached\n", d.Name, formatBytes(d.Written))
	}
	return nil
}

func testAlert(disk bool) error {
	a := alert{
		Kind:        alertApp,
		Group:       "ExampleApp",
		WindowLabel: "the last hour",
		Bytes:       gb(24.6),
		Limit:       gb(20),
		Rate:        85e6,
		Test:        true,
		Targets: []target{
			{PID: 4242, Name: "ExampleApp Helper", Path: "/Applications/ExampleApp.app/Contents/MacOS/ExampleApp Helper", Bytes: gb(21.3)},
			{PID: 4243, Name: "ExampleApp", Path: "/Applications/ExampleApp.app/Contents/MacOS/ExampleApp", Bytes: gb(3.3)},
		},
	}
	if disk {
		a = alert{
			Kind:        alertDisk,
			Group:       "All disks",
			WindowLabel: "the last hour",
			Bytes:       gb(61.2),
			Limit:       gb(60),
			Rate:        19e6,
			Test:        true,
			Top:         []groupTotal{{"ExampleApp", gb(38.4)}, {"Backup Agent", gb(9.1)}, {"Browser", gb(2.2)}},
			Disks:       []groupTotal{{"Internal SSD · Example SSD 1TB", gb(52.7)}, {"External SSD · Example Portable SSD", gb(8.5)}},
		}
		if runtime.GOOS == "darwin" {
			a.Swap = gb(38.4)
			a.Top[0].Name = swapGroupName
			a.Memory = []memoryUse{
				{Name: "Example Emulator (has quit)", Detail: "/opt/example/emulator -avd Phone", Bytes: 5800 << 20},
				{Name: "ExampleApp", Detail: "/Applications/ExampleApp.app/Contents/MacOS/ExampleApp", Bytes: 2300 << 20},
				{Name: "Browser", Detail: "/Applications/Browser.app/Contents/MacOS/Browser", Bytes: 900 << 20},
			}
		}
	}
	// A test never terminates anything, so offering Quit is safe here.
	c := prompt(a, !disk)
	names := map[choice]string{choiceDismissed: "dismissed", choiceRemind: "remind later", choiceMute: "mute 24h", choiceQuit: "quit"}
	fmt.Println("you chose:", names[c])
	return nil
}
