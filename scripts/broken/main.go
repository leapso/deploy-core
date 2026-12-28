// Fake version for the tests (scripts/integration.sh): it announces 0.1.2 but stops at
// startup. Deploy must then go back to the previous version unattended.
package main

import (
	"fmt"
	"os"

	"deploy-core/internal/core"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("0.1.2")
		return
	}
	if back, err := core.GuardUpdate("/var/lib/deploy-core", "0.1.2"); back && err == nil {
		os.Exit(0) // the supervisor starts the old version again
	}
	os.Exit(1)
}
