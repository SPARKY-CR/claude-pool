package commands

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"claude/internal/config"
)

// Logs prints the gateway structured log (~/.claude_gateway.log by
// default; CLAUDE_GATEWAY_LOG / gateway_log_path override). It is
// the quick way to diagnose rate limits, pool decisions and why a
// new web conversation was created, without hunting for the file.
//
//	claude logs              last 100 lines
//	claude logs --tail 500
//	claude logs --follow     keep printing new lines (Ctrl+C stops)
func Logs(tail int, follow bool) error {
	path := config.GatewayLogPath()
	if path == "" {
		return fmt.Errorf("gateway log file is disabled (CLAUDE_GATEWAY_LOG=off)")
	}
	if tail <= 0 {
		tail = 100
	}
	lines, err := readLastLines(path, tail)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("no gateway log yet at %s; start the gateway first: %s serve", path, SelfCmd())
		}
		return err
	}
	fmt.Fprintf(os.Stderr, "Gateway log: %s (last %d lines%s)\n", disp(path), len(lines), map[bool]string{true: ", following - Ctrl+C stops", false: ""}[follow])
	for _, line := range lines {
		fmt.Println(disp(line))
	}
	if !follow {
		return nil
	}
	stop := make(chan struct{})
	// Ctrl+C ends the process by default; followLog also stops on
	// the stop channel for tests/embedders.
	return followLog(path, os.Stdout, stop)
}

// readLastLines returns the last n lines of a (possibly large) log
// file without loading it all: it scans backwards in chunks.
func readLastLines(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const chunk = 32 << 10
	var buf []byte
	pos := info.Size()
	newlines := 0
	for pos > 0 && newlines <= n {
		read := int64(chunk)
		if read > pos {
			read = pos
		}
		pos -= read
		part := make([]byte, read)
		if _, err := f.ReadAt(part, pos); err != nil && err != io.EOF {
			return nil, err
		}
		newlines += strings.Count(string(part), "\n")
		buf = append(part, buf...)
	}
	lines := strings.Split(strings.TrimSuffix(string(buf), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil, nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// followLog prints appended lines until stop closes. It handles
// rotation (file shrinks or is replaced) by reopening from the
// start of the new file.
func followLog(path string, out io.Writer, stop <-chan struct{}) error {
	var offset int64
	if info, err := os.Stat(path); err == nil {
		offset = info.Size()
	}
	writer := bufio.NewWriter(out)
	defer writer.Flush()
	pending := "" // partial line carried across polls
	for {
		select {
		case <-stop:
			return nil
		case <-time.After(250 * time.Millisecond):
		}
		info, err := os.Stat(path)
		if err != nil {
			continue // rotated away momentarily; retry
		}
		if info.Size() < offset {
			offset = 0 // rotated/truncated: new file
		}
		if info.Size() == offset {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		if _, err := f.Seek(offset, io.SeekStart); err == nil {
			data, _ := io.ReadAll(f)
			offset += int64(len(data))
			pending += string(data)
			for {
				i := strings.IndexByte(pending, '\n')
				if i < 0 {
					break
				}
				// Log lines are untrusted display text.
				fmt.Fprintln(writer, disp(strings.TrimSuffix(pending[:i], "\r")))
				pending = pending[i+1:]
			}
			writer.Flush()
		}
		f.Close()
	}
}
