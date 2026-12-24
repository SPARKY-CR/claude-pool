//go:build !linux && !android && !darwin

package render

// terminalWidth is not implemented on this platform (Windows);
// Width falls back to $COLUMNS, then 80.
func terminalWidth() int { return 0 }
