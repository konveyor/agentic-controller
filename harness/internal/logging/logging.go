package logging

import (
	"io"
	"os"
	"sync/atomic"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var logger *zap.SugaredLogger

// tee, when set, receives a copy of every log line after it reaches
// stderr. The recorder sets it to record the container log (ADR 0024 §1);
// the writer must not block.
var tee atomic.Pointer[io.Writer]

// output writes to stderr first — the container log is byte-for-byte what
// it always was, whatever the tee does — and then to the tee.
type output struct{}

func (output) Write(p []byte) (int, error) {
	n, err := os.Stderr.Write(p)
	if t := tee.Load(); t != nil {
		_, _ = (*t).Write(p)
	}
	return n, err
}

// SetTee installs w to receive a copy of the harness's log output; nil
// removes it.
func SetTee(w io.Writer) {
	if w == nil {
		tee.Store(nil)
		return
	}
	tee.Store(&w)
}

// TeeWriter wraps w (typically os.Stderr) so that whatever is written to
// it also reaches the installed tee. Used for output the harness relays
// from a child process (goose), which is part of the container log too.
func TeeWriter(w io.Writer) io.Writer {
	return teeWriter{w}
}

type teeWriter struct{ w io.Writer }

func (t teeWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if tw := tee.Load(); tw != nil {
		_, _ = (*tw).Write(p)
	}
	return n, err
}

func init() {
	logger = newLogger()
}

func newLogger() *zap.SugaredLogger {
	cfg := zap.NewDevelopmentEncoderConfig()
	cfg.EncodeLevel = zapcore.CapitalColorLevelEncoder
	cfg.EncodeTime = zapcore.ISO8601TimeEncoder

	core := zapcore.NewCore(
		zapcore.NewConsoleEncoder(cfg),
		zapcore.AddSync(output{}),
		zapcore.DebugLevel,
	)
	return zap.New(core).Sugar()
}

func Info(format string, a ...any) {
	logger.Infof(format, a...)
}

func Ok(format string, a ...any) {
	logger.Infof("[ok] "+format, a...)
}

func Warn(format string, a ...any) {
	logger.Warnf(format, a...)
}

func Err(format string, a ...any) {
	logger.Errorf(format, a...)
}

func Fatal(format string, a ...any) {
	logger.Fatalf(format, a...)
}

func Header(format string, a ...any) {
	logger.Infof("[header] "+format, a...)
}
