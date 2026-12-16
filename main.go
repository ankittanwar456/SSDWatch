package main

import (
	"flag"
	"fmt"
	"os"
)

const version = "1.0.1"

const usage = `ssdwatch %s — warns you when an app writes a dangerous amount of data to your SSD.

Usage:
  ssdwatch install            start watching now and at every login
  ssdwatch uninstall          stop watching and remove the login item
  ssdwatch top [flags]        live list of processes writing to disk
       --sort total            rank by bytes written since each process started
       --once                  print one table and exit
  ssdwatch run [--dry-run]    run the watcher in the foreground
  ssdwatch test-alert         show a sample warning dialog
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
	if err := dispatch(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "ssdwatch:", err)
		os.Exit(1)
	}
}

func dispatch(cmd string, args []string) error {
	switch cmd {
	case "run":
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		dryRun := fs.Bool("dry-run", false, "print warnings instead of showing dialogs, never terminate anything")
		cfgPath := fs.String("config", "", "config file path")
		if err := fs.Parse(args); err != nil {
			return err
		}
		path := *cfgPath
		if path == "" {
			var err error
			if path, err = defaultConfigPath(); err != nil {
				return err
			}
		}
		return runDaemon(path, *dryRun)
	case "top":
		return runTop(args)
	case "install":
		return installAgent()
	case "uninstall":
		return uninstallAgent()
	case "test-alert":
		return testAlert()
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
		fmt.Printf("%-24s %s written since attached\n", d.ID, formatBytes(d.Written))
	}
	return nil
}

func testAlert() error {
	a := alert{
		Kind:        alertApp,
		Group:       "ExampleApp",
		WindowLabel: "the last hour",
		Bytes:       gb(24.6),
		Limit:       gb(20),
		Rate:        85e6,
		Targets: []target{
			{PID: 4242, Name: "ExampleApp Helper", Path: "/Applications/ExampleApp.app/Contents/MacOS/ExampleApp Helper", Bytes: gb(21.3)},
		},
	}
	c := prompt(a.title()+" (test)", a.summary(), a.message(), false)
	names := map[choice]string{choiceDismissed: "dismissed", choiceRemind: "remind later", choiceMute: "mute 24h", choiceQuit: "quit"}
	fmt.Println("you chose:", names[c])
	return nil
}
