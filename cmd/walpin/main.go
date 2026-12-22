// Command walpin: "walpin proxy" routes tenants by pin, "walpin run" releases
// pins and reaps dead proxies, and "walpin init" creates the pin store.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/apjapj/walpin"
)

func versionString() string { return walpin.Version }

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "run":
			os.Exit(run(os.Args[2:]))
		case "proxy":
			os.Exit(proxyCmd(os.Args[2:]))
		case "check":
			os.Exit(checkCmd(os.Args[2:]))
		case "plan":
			os.Exit(planCmd(os.Args[2:]))
		case "drift":
			os.Exit(driftCmd(os.Args[2:]))
		case "status":
			os.Exit(statusCmd(os.Args[2:]))
		case "progress":
			os.Exit(progressCmd(os.Args[2:]))
		case "top":
			os.Exit(topCmd(os.Args[2:]))
		case "finish":
			os.Exit(finishCmd(os.Args[2:]))
		case "ramp":
			os.Exit(rampCmd(os.Args[2:]))
		case "init":
			os.Exit(initStore(os.Args[2:]))
		case "sequences":
			os.Exit(sequencesCmd(os.Args[2:]))
		case "store":
			os.Exit(storeCmd(os.Args[2:]))
		}
	}
	version := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *version {
		fmt.Println("walpin", walpin.Version)
		return
	}
	fmt.Fprintln(os.Stderr, "usage: walpin init (-store PATH | -store-dsn DSN) | walpin run [flags] | walpin proxy [flags] | walpin status [flags] | walpin progress [flags] | walpin top [flags] | walpin finish [flags] | walpin ramp set|show|pause|resume|history | walpin store version|upgrade | walpin check -blue DSN -green DSN | walpin plan [flags] | walpin drift -blue DSN -green DSN | walpin sequences -blue DSN -green DSN | walpin -version")
	os.Exit(1)
}
