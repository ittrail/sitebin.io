//go:build ee

package containers

import "os"

// lvOwner has nothing to say on Windows, where no test runs a server.
func lvOwner(os.FileInfo) string { return "1000:1000" }
