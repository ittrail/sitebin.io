//go:build ee

package cluster

import (
	"fmt"
	"strings"

	"github.com/ittrail/sitebin.io/internal/store"
)

// restoresShown is how many sites RestoreWarnings names: after a restore of
// the whole instance it can be every one with a database.
const restoresShown = 20

// RestoreWarnings are what the operator of the writer should know before
// another node becomes the writer: a line per site with a restored database
// whose consistent copy still waits here. No start on another node has it.
func RestoreWarnings(dataDir string) []string {
	list, err := store.WaitingRestores(dataDir)
	var out []string
	for i, w := range list {
		if i == restoresShown {
			out = append(out, fmt.Sprintf("The same goes for %d more sites.", len(list)-i))
			break
		}
		db, verb := "database ", "waits"
		if len(w.Services) > 1 {
			db, verb = "databases ", "wait"
		}
		out = append(out, "Site "+w.Site+": the restored consistent copy of its "+db+strings.Join(w.Services, ", ")+" still "+verb+" for the project's next start, and will stay on this node: "+
			"with another writer the project starts on the files the backup copied while it was running. Start the project first and let it finish, or restore the version again afterwards.")
	}
	if err != nil {
		out = append(out, "Whether restored databases still wait on this node cannot be checked everywhere: "+oneLine(err.Error()))
	}
	return out
}
