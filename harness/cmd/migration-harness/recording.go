package main

import (
	"fmt"
	"time"

	"github.com/konveyor/agentic-controller/recording"
	recordinghub "github.com/konveyor/agentic-controller/recording/hub"
	recordings3 "github.com/konveyor/agentic-controller/recording/s3"
)

// recordingFinalizeTimeout bounds the recorder's exit work — the last
// flush, the terminal meta.json and best-effort compaction — well inside
// the pod's default 30s termination grace period. meta.json is written
// before compaction, so a timeout costs compaction, never the state.
const recordingFinalizeTimeout = 20 * time.Second

// newRecordingSink builds the sink the controller projected.
func newRecordingSink(cfg recording.HarnessConfig) (recording.Sink, error) {
	switch cfg.Sink {
	case recording.SinkS3:
		return recordings3.NewFromConfig(cfg.S3)
	case recording.SinkHub:
		return recordinghub.NewFromConfig(cfg.Hub)
	default:
		return nil, fmt.Errorf("sink %q is not supported by this harness", cfg.Sink)
	}
}
