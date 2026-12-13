// shanty is a terminal multiplexer wrapper with Dracula theme and agent pane control.
package main

import (
	"os"

	"github.com/intigraph/shanty/internal/cmd"
	"github.com/intigraph/shanty/internal/stread"
)

func main() {
	// A status render may hand a slow st read to a detached copy of shanty.
	if stread.RunDisplayRefresher() {
		return
	}
	stread.EnableDisplayRefresher()
	os.Exit(cmd.Execute())
}
