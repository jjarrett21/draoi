package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

var version string // set by a release build with -ldflags "-X main.version=..."

func printVersion() {
	v := version
	// "go install ...@v1.2.3" stamps no variable, but records the module's version.
	if info, ok := debug.ReadBuildInfo(); v == "" && ok {
		v = info.Main.Version
	}
	if v == "" || v == "(devel)" {
		v = "a build from source"
	}
	fmt.Printf("draoi %s %s/%s\n", v, runtime.GOOS, runtime.GOARCH)
}
