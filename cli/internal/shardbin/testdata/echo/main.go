// Command echo stands in for a shard binary in the tests of package shardbin: it prints how it
// was run, or fails the way a mode that could not run does.
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "fail" {
		fmt.Println("said before failing")
		fmt.Fprintln(os.Stderr, "the mode failed")
		os.Exit(3)
	}

	fmt.Printf("mode=%s args=%v env=%s\n", os.Args[1], os.Args[2:], os.Getenv("SHARDBIN_TEST"))
}
