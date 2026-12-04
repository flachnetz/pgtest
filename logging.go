package pgtest

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"runtime"
)

type logger interface {
	Log(...any)
	Logf(fmt string, args ...any)
}

type nopLogger struct{}

func (nopLogger) Log(...any)          {}
func (nopLogger) Logf(string, ...any) {}

// Logging to a finished test panics, and a server outlives the test that started it.
type stderrLogger struct{}

func (stderrLogger) Log(args ...any) {
	_, _ = fmt.Fprintln(os.Stderr, append([]any{"pgtest:"}, args...)...)
}

func (stderrLogger) Logf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, "pgtest: "+format+"\n", args...)
}

func logWriter(l logger, prefix string) io.Writer {
	reader, writer := io.Pipe()

	go writerScanner(l, reader, prefix)
	runtime.SetFinalizer(writer, closeWriter)

	return writer
}

func writerScanner(l logger, reader *io.PipeReader, prefix string) {
	defer func() { _ = reader.Close() }()

	scanner := bufio.NewScanner(reader)

	for scanner.Scan() {
		if scanner.Text() != "" {
			l.Log(prefix, " ", scanner.Text())
		}
	}

	// ignore errors
	_ = scanner.Err()
}

func closeWriter(writer *io.PipeWriter) {
	_ = writer.Close()
}
