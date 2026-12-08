package skills

import (
	"fmt"
	"io"
	"os"
)

// LogOutput is where the loader's progress goes: stderr, and — when the
// run is recorded — also the file the harness relays to the recording
// sink (ADR 0024 §1). Set once, by the loader's main, before any work.
var LogOutput io.Writer = os.Stderr

// logf reports progress from the loader, which runs as a one-shot container
// whose stderr is what an operator reads with `kubectl logs`. Deliberately not
// the controller's logr: nothing here reconciles, and a structured logger
// would bury a one-line explanation of which skill was wrong.
func logf(format string, args ...any) {
	_, _ = fmt.Fprintf(LogOutput, format+"\n", args...)
}
